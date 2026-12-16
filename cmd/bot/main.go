// Command bot runs the Secret Santa Telegram bot.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"santa/internal/config"
	"santa/internal/db"
	"santa/internal/logx"
	"santa/internal/telegram"
	"santa/internal/telegram/handlers"
	"santa/internal/worker"
)

func main() {
	start := time.Now()
	path := os.Getenv("SANTA_CONFIG")
	if path == "" {
		path = "config.yaml"
	}
	cfg, err := config.Load(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logger.Info("app.starting", slog.String("event", "app.starting"), slog.String("component", "app"))

	dbPath := os.Getenv("SANTA_DB")
	if dbPath == "" {
		dbPath = "/data/santa.db"
		if _, err := os.Stat("/data"); err != nil {
			dbPath = "data/santa.db"
		}
	}
	d, err := db.Open(dbPath, logger)
	if err != nil {
		logger.Error("database.operation_failed", slog.String("event", "database.operation_failed"), slog.String("component", "database"), slog.String("error_kind", logx.SafeErr(err)))
		os.Exit(1)
	}
	defer d.Close()

	client, err := telegram.New(cfg.Telegram.Token, cfg.Telegram.APIURL, logger)
	if err != nil {
		logger.Error("telegram.client.failed", slog.String("error_kind", logx.SafeErr(err)))
		os.Exit(1)
	}

	// Super-admins inherit ordinary admin permissions (section 4).
	admins := cfg.Admins
	for _, sa := range cfg.SuperAdmins {
		known := false
		for _, a := range admins {
			if a == sa {
				known = true
			}
		}
		if !known {
			admins = append(admins, sa)
		}
	}

	hub, err := handlers.NewHub(d, clockReal{}, client, admins, cfg.SuperAdmins, logger)
	if err != nil {
		logger.Error("templates.loaded", slog.String("error_kind", logx.SafeErr(err)))
		os.Exit(1)
	}
	if err := client.SetCommandSets(context.Background(), buildCommandScopes(hub, admins, cfg.SuperAdmins)); err != nil {
		logger.Warn("telegram.commands.failed", slog.String("error_kind", logx.SafeErr(err)))
	}

	renderer := func(_ context.Context, templateID string, payload json.RawMessage) (string, error) {
		return hub.RenderPayload(templateID, payload)
	}
	outbox := worker.NewOutbox(d.DB, client, renderer, clockReal{}, logger)
	// Record per-message delivery state for anonymous chat messages.
	outbox.SetOnDelivered(func(ctx context.Context, replyRef int64, ok bool) {
		state := "SENT"
		if !ok {
			state = "FAILED"
		}
		_, _ = d.ExecContext(ctx, `UPDATE chat_messages SET delivery_state=?, delivered_at=? WHERE id=?`, state, time.Now().UnixMilli(), replyRef)
	})
	// Revalidate relevance before sending: cancelled/finished games never
	// receive stale actionable notifications (spec sections 10, 15).
	outbox.SetRevalidator(func(ctx context.Context, gameID int64, notifType string) bool {
		if gameID == 0 || notifType == "SYSTEM" {
			return true
		}
		var status string
		if err := d.QueryRowContext(ctx, `SELECT status FROM games WHERE id=?`, gameID).Scan(&status); err != nil {
			return false
		}
		return status == "DRAFT" || status == "REGISTRATION" || status == "WAITING" || status == "ACTIVE"
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Router: durable update dedup committed with side effects.
	router := telegram.NewRouter(d.DB, func(ctx context.Context, tx telegram.DBTX, env telegram.Envelope) error {
		return hub.HandleEnvelopeTx(ctx, tx, env)
	}, logger)
	router.SetAfterCommit(hub.Flush)
	poller := telegram.NewPoller(client, router.Handle, logger)

	scheduler := hub.Scheduler()
	go scheduler.Run(ctx)
	go outbox.Run(ctx)
	go poller.Run(ctx)
	go operationalSummary(ctx, logger, d, 60*time.Second)

	logger.Info("app.ready", slog.String("event", "app.ready"), slog.String("component", "app"), slog.Int64("startup_ms", time.Since(start).Milliseconds()))

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	logger.Info("app.shutdown.started", slog.String("event", "app.shutdown.started"), slog.String("component", "app"))
	cancel()
	// Give workers a grace period to finish/leave recoverable leases.
	time.Sleep(2 * time.Second)
	logger.Info("app.shutdown.completed", slog.String("event", "app.shutdown.completed"), slog.String("component", "app"))
}

// buildCommandScopes publishes user commands to everyone and admin/super-admin
// commands as per-chat scopes for the configured role holders (spec 11.2).
func buildCommandScopes(hub *handlers.Hub, admins, superAdmins []int64) []telegram.CommandScopeSet {
	sets := handlers.CommandSetsToTelegram(hub.CommandSets())
	user, admin, super := sets[0], sets[1], sets[2]
	out := []telegram.CommandScopeSet{user}
	// A chat scope replaces the default menu, so admin scopes must include
	// the user commands too; super-admin scopes include all three.
	adminAll := append(append([]telegram.BotCommand{}, user.Commands...), admin.Commands...)
	superAll := append(append([]telegram.BotCommand{}, adminAll...), super.Commands...)
	for _, id := range admins {
		out = append(out, telegram.CommandScopeSet{Scope: fmt.Sprintf("chat:%d", id), Commands: adminAll})
	}
	superSeen := map[int64]bool{}
	for _, id := range superAdmins {
		superSeen[id] = true
		out = append(out, telegram.CommandScopeSet{Scope: fmt.Sprintf("chat:%d", id), Commands: superAll})
	}
	_ = super
	return out
}

// operationalSummary emits app.operational_summary every interval
// (spec section 16.2): game state, roster, queue depth, failures.
func operationalSummary(ctx context.Context, logger *slog.Logger, d *db.DB, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var state string
		var registered, pending, failed int
		var oldest *int64
		_ = d.QueryRowContext(ctx, `SELECT status FROM games WHERE status IN ('DRAFT','REGISTRATION','WAITING','ACTIVE') LIMIT 1`).Scan(&state)
		_ = d.QueryRowContext(ctx, `SELECT COUNT(*) FROM participants WHERE status='REGISTERED'`).Scan(&registered)
		_ = d.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications WHERE status='PENDING'`).Scan(&pending)
		_ = d.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications WHERE status='FAILED'`).Scan(&failed)
		_ = d.QueryRowContext(ctx, `SELECT MIN(created_at) FROM notifications WHERE status='PENDING'`).Scan(&oldest)
		var oldestAge int64
		if oldest != nil {
			oldestAge = time.Now().UnixMilli() - *oldest
			if oldestAge < 0 {
				oldestAge = 0
			}
		}
		logger.Info("app.operational_summary",
			slog.String("event", "app.operational_summary"), slog.String("component", "app"),
			slog.String("game_state", state), slog.Int("participants", registered),
			slog.Int("pending_count", pending), slog.Int("failed_count", failed),
			slog.Int64("oldest_pending_age_ms", oldestAge))
	}
}

// clockReal is the production clock.
type clockReal struct{}

func (clockReal) Now() time.Time { return time.Now() }

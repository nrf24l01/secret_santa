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

	hub := handlers.NewHub(d, clockReal{}, client, admins, cfg.SuperAdmins, logger)
	if err := client.SetCommandSets(context.Background(), handlers.CommandSetsToTelegram(hub.CommandSets())); err != nil {
		logger.Warn("telegram.commands.failed", slog.String("error_kind", logx.SafeErr(err)))
	}

	renderer := func(_ context.Context, templateID string, payload json.RawMessage) (string, error) {
		return hub.RenderPayload(templateID, payload)
	}
	outbox := worker.NewOutbox(d.DB, client, renderer, clockReal{}, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Router: durable update dedup committed with side effects.
	router := telegram.NewRouter(d.DB, func(ctx context.Context, tx telegram.DBTX, env telegram.Envelope) error {
		return hub.HandleEnvelopeTx(ctx, tx, env)
	}, logger)
	poller := telegram.NewPoller(client, router.Handle, logger)

	scheduler := hub.Scheduler()
	go scheduler.Run(ctx)
	go outbox.Run(ctx)
	go poller.Run(ctx)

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

// clockReal is the production clock.
type clockReal struct{}

func (clockReal) Now() time.Time { return time.Now() }

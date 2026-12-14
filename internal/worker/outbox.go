// Package worker implements durable background delivery.
package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"time"

	"github.com/go-telegram/bot"

	"santa/internal/clock"
	"santa/internal/logx"
	"santa/internal/telegram"
)

// Notification is one queued outbound message.
type Notification struct {
	ID             int64
	GameID         int64
	TelegramChatID int64
	Type           string
	TemplateID     string
	Payload        json.RawMessage
	Idempotency    string
	StreamKey      string
	Sequence       int64
}

// Sender delivers rendered messages and returns the Telegram message ID.
type Sender interface {
	SendMessage(ctx context.Context, chatID int64, html string, kb telegram.InlineKeyboard) (int64, error)
}

// RenderFunc renders a stored payload snapshot through the trusted bundle.
type RenderFunc func(ctx context.Context, templateID string, payload json.RawMessage) (string, error)

// claimRecord is one claimed notification row.
type claimRecord struct {
	id         int64
	chatID     int64
	templateID string
	payload    string
	streamKey  *string
	sequence   *int64
	gameID     int64
}

// Outbox delivers queued notifications with retries and stream ordering.
type Outbox struct {
	db          *sql.DB
	sender      Sender
	render      RenderFunc
	clk         clock.Clock
	log         *slog.Logger
	rnd         *rand.Rand
	maxAttempts int
}

// NewOutbox builds the worker. Log and clock may be nil.
func NewOutbox(d *sql.DB, sender Sender, render RenderFunc, clk clock.Clock, log *slog.Logger) *Outbox {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if clk == nil {
		clk = clock.Real{}
	}
	if render == nil {
		render = func(_ context.Context, _ string, _ json.RawMessage) (string, error) {
			return "", errors.New("no renderer configured")
		}
	}
	return &Outbox{
		db: d, sender: sender, render: render, clk: clk, log: log,
		rnd:         rand.New(rand.NewSource(time.Now().UnixNano())),
		maxAttempts: 10,
	}
}

// Enqueuer is the transaction-bound enqueue target.
type Enqueuer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Enqueue inserts a notification inside the caller's transaction,
// deduplicating on idempotency_key.
func Enqueue(ctx context.Context, tx Enqueuer, n Notification) (int64, error) {
	now := time.Now().UnixMilli()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO notifications
			(game_id, telegram_chat_id, type, template_id, payload, idempotency_key, stream_key, sequence, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'PENDING', ?, ?)
		ON CONFLICT (idempotency_key) DO NOTHING`,
		n.GameID, n.TelegramChatID, n.Type, n.TemplateID, string(n.Payload), n.Idempotency, n.StreamKey, n.Sequence, now, now)
	if err != nil {
		return 0, fmt.Errorf("outbox: enqueue: %w", err)
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// CancelForGame cancels all pending notifications of a game.
func CancelForGame(ctx context.Context, d *sql.DB, gameID int64) error {
	_, err := d.ExecContext(ctx,
		`UPDATE notifications SET status='CANCELLED', updated_at=? WHERE game_id=? AND status IN ('PENDING','PROCESSING')`,
		time.Now().UnixMilli(), gameID)
	if err != nil {
		return fmt.Errorf("outbox: cancel: %w", err)
	}
	return nil
}

// Run processes the queue until ctx is cancelled.
func (o *Outbox) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := o.ProcessOnce(ctx); err != nil && ctx.Err() == nil {
			o.log.Warn("outbox.cycle.failed", logx.Event("outbox.failed"), logx.Component("outbox"), slog.String("error_kind", logx.SafeErr(err)))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ProcessOnce claims and delivers one batch of due notifications.
func (o *Outbox) ProcessOnce(ctx context.Context) error {
	now := o.clk.Now().UnixMilli()
	rows, err := o.db.QueryContext(ctx, `
		SELECT id, telegram_chat_id, template_id, payload, stream_key, sequence, game_id
		FROM notifications
		WHERE (status = 'PENDING' AND (next_attempt_at IS NULL OR next_attempt_at <= ?))
		   OR (status = 'PROCESSING' AND lease_until IS NOT NULL AND lease_until <= ?)
		ORDER BY id LIMIT 20`, now, now)
	if err != nil {
		return fmt.Errorf("outbox: claim: %w", err)
	}
	var batch []claimRecord
	err = func() error {
		defer rows.Close()
		for rows.Next() {
			var c claimRecord
			if err := rows.Scan(&c.id, &c.chatID, &c.templateID, &c.payload, &c.streamKey, &c.sequence, &c.gameID); err != nil {
				return fmt.Errorf("outbox: scan: %w", err)
			}
			batch = append(batch, c)
		}
		return rows.Err()
	}()
	if err != nil {
		return err
	}
	lease := now + int64(5*time.Minute/time.Millisecond)
	for _, c := range batch {
		if !o.claimOne(ctx, c.id, lease) {
			continue
		}
		o.deliver(ctx, c)
	}
	return nil
}

// claimOne atomically leases a notification; false means someone else won.
func (o *Outbox) claimOne(ctx context.Context, id, leaseUntil int64) bool {
	now := o.clk.Now().UnixMilli()
	res, err := o.db.ExecContext(ctx, `
		UPDATE notifications SET status='PROCESSING', lease_until=?
		WHERE id=? AND (
			(status = 'PENDING' AND (next_attempt_at IS NULL OR next_attempt_at <= ?))
			OR (status = 'PROCESSING' AND lease_until IS NOT NULL AND lease_until <= ?)
		)`, leaseUntil, id, now, now)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		o.log.Debug("outbox.claimed", logx.Event("outbox.claimed"), logx.Component("outbox"))
	}
	return n > 0
}

// deliver sends one claimed notification and records the outcome.
func (o *Outbox) deliver(ctx context.Context, c claimRecord) {
	if c.streamKey != nil && c.sequence != nil {
		var pred int
		_ = o.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM notifications WHERE stream_key = ? AND sequence < ? AND status IN ('PENDING','PROCESSING') AND id <> ?`,
			*c.streamKey, *c.sequence, c.id).Scan(&pred)
		if pred > 0 {
			_ = o.release(ctx, c.id)
			return
		}
	}
	html, err := o.render(ctx, c.templateID, json.RawMessage(c.payload))
	if err != nil {
		o.log.Error("outbox.render.failed", logx.Event("outbox.failed"), logx.Component("outbox"),
			slog.String("error_kind", logx.SafeErr(err)))
		_ = o.markFailed(ctx, c.id, "bad_payload")
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	msgID, sendErr := o.sender.SendMessage(sendCtx, c.chatID, html, nil)
	cancel()
	if sendErr == nil {
		_ = o.markSent(ctx, c.id, msgID)
		o.log.Info("outbox.sent", logx.Event("outbox.sent"), logx.Component("outbox"), slog.String("notification_type", c.templateID))
		return
	}
	o.handleSendError(ctx, c.id, sendErr)
}

func (o *Outbox) handleSendError(ctx context.Context, id int64, err error) {
	var tmr *bot.TooManyRequestsError
	attempts := o.attempts(ctx, id)
	switch {
	case errors.As(err, &tmr):
		_ = o.markRetry(ctx, id, attempts+1, o.clk.Now().UnixMilli()+int64(time.Duration(tmr.RetryAfter)*time.Second/time.Millisecond), "rate_limit")
		o.log.Warn("outbox.retry_scheduled", logx.Event("outbox.retry_scheduled"), logx.Component("outbox"),
			slog.String("error_kind", "rate_limit"), slog.Int("attempt", attempts+1))
	case errors.Is(err, bot.ErrorForbidden), errors.Is(err, bot.ErrorBadRequest):
		_ = o.markFailed(ctx, id, logx.SafeErr(err))
		o.log.Warn("outbox.failed", logx.Event("outbox.failed"), logx.Component("outbox"), slog.String("error_kind", logx.SafeErr(err)))
	default:
		if attempts+1 >= o.maxAttempts {
			_ = o.markFailed(ctx, id, logx.SafeErr(err))
			o.log.Error("outbox.failed", logx.Event("outbox.failed"), logx.Component("outbox"), slog.String("error_kind", logx.SafeErr(err)))
			return
		}
		backoff := time.Duration(1<<uint(attempts)) * time.Second
		if backoff > 5*time.Minute {
			backoff = 5 * time.Minute
		}
		backoff += time.Duration(o.rnd.Int63n(int64(backoff / 4)))
		_ = o.markRetry(ctx, id, attempts+1, o.clk.Now().UnixMilli()+int64(backoff/time.Millisecond), logx.SafeErr(err))
		o.log.Warn("outbox.retry_scheduled", logx.Event("outbox.retry_scheduled"), logx.Component("outbox"),
			slog.String("error_kind", logx.SafeErr(err)), slog.Int("attempt", attempts+1), slog.Int64("retry_in_ms", backoff.Milliseconds()))
	}
}

func (o *Outbox) attempts(ctx context.Context, id int64) int {
	var a int
	_ = o.db.QueryRowContext(ctx, `SELECT attempts FROM notifications WHERE id=?`, id).Scan(&a)
	return a
}

func (o *Outbox) markSent(ctx context.Context, id, msgID int64) error {
	_, err := o.db.ExecContext(ctx,
		`UPDATE notifications SET status='SENT', telegram_message_id=?, lease_until=NULL, attempts=attempts+1, updated_at=? WHERE id=?`,
		msgID, time.Now().UnixMilli(), id)
	return err
}

func (o *Outbox) markRetry(ctx context.Context, id int64, attempts int, nextAt int64, kind string) error {
	_, err := o.db.ExecContext(ctx,
		`UPDATE notifications SET status='PENDING', attempts=?, next_attempt_at=?, lease_until=NULL, last_error=?, updated_at=? WHERE id=?`,
		attempts, nextAt, kind, time.Now().UnixMilli(), id)
	return err
}

func (o *Outbox) markFailed(ctx context.Context, id int64, kind string) error {
	_, err := o.db.ExecContext(ctx,
		`UPDATE notifications SET status='FAILED', lease_until=NULL, last_error=?, updated_at=? WHERE id=?`,
		kind, time.Now().UnixMilli(), id)
	return err
}

func (o *Outbox) release(ctx context.Context, id int64) error {
	_, err := o.db.ExecContext(ctx, `UPDATE notifications SET status='PENDING', lease_until=NULL WHERE id=?`, id)
	return err
}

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
	"strings"
	"time"

	"github.com/go-telegram/bot"

	"santa/internal/clock"
	"santa/internal/logx"
	"santa/internal/telegram"
)

// Notification is one queued outbound message.
type Notification struct {
	ID              int64
	GameID          int64
	TelegramChatID  int64
	Type            string
	TemplateID      string
	Payload         json.RawMessage
	Idempotency     string
	StreamKey       string
	Sequence        int64
	ReplyRef        int64 // internal reference (e.g. chat_messages.id) for delivery state
	NextAttemptAtMs int64 // earliest send time; 0 = as soon as possible
	Keyboard        telegram.InlineKeyboard
	PhotoFileID     string // Telegram file ID when the notification carries an image
	StatusMsgID     int64  // editable status line shown to the sender (chat)
}

// Sender delivers rendered messages and returns the Telegram message ID.
type Sender interface {
	SendMessage(ctx context.Context, chatID int64, html string, kb telegram.InlineKeyboard) (int64, error)
	// SendPhoto delivers an image by Telegram file ID with an optional
	// HTML caption; empty caption sends the image alone.
	SendPhoto(ctx context.Context, chatID int64, fileID, caption string, kb telegram.InlineKeyboard) (int64, error)
	// EditMessage replaces the text of a previously sent bot message.
	EditMessage(ctx context.Context, chatID, msgID int64, html string, kb telegram.InlineKeyboard) error
}

// RenderFunc renders a stored payload snapshot through the trusted bundle.
type RenderFunc func(ctx context.Context, templateID string, payload json.RawMessage) (string, error)

// claimRecord is one claimed notification row.
type claimRecord struct {
	id          int64
	chatID      int64
	templateID  string
	payload     string
	streamKey   *string
	sequence    *int64
	gameID      int64
	replyRef    int64
	keyboard    string
	photoFileID string
	statusMsgID int64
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
	onDelivered func(ctx context.Context, replyRef int64, ok bool)
	revalidate  func(ctx context.Context, gameID int64, notifType string) bool
}

// SetOnDelivered registers a callback invoked after each delivery attempt
// for notifications carrying an internal reply reference (chat messages).
func (o *Outbox) SetOnDelivered(fn func(ctx context.Context, replyRef int64, ok bool)) {
	o.onDelivered = fn
}

// SetRevalidator registers a relevance check executed before sending;
// false cancels the notification (spec sections 10 and 15).
func (o *Outbox) SetRevalidator(fn func(ctx context.Context, gameID int64, notifType string) bool) {
	o.revalidate = fn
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

// KB builds an inline keyboard from rows of buttons.
func KB(rows ...[]telegram.Button) telegram.InlineKeyboard {
	return rows
}

// Enqueuer is the transaction-bound enqueue target.
type Enqueuer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Enqueue inserts a notification inside the caller's transaction,
// deduplicating on idempotency_key.
func Enqueue(ctx context.Context, tx Enqueuer, n Notification) (int64, error) {
	now := time.Now().UnixMilli()
	kbJSON, err := json.Marshal(n.Keyboard)
	if err != nil {
		return 0, fmt.Errorf("outbox: keyboard: %w", err)
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO notifications
			(game_id, telegram_chat_id, type, template_id, payload, idempotency_key, stream_key, sequence, status, created_at, updated_at, keyboard, reply_ref, photo_file_id, status_msg_id, next_attempt_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'PENDING', ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (idempotency_key) DO NOTHING`,
		n.GameID, n.TelegramChatID, n.Type, n.TemplateID, string(n.Payload), n.Idempotency, n.StreamKey, n.Sequence,
		now, now, string(kbJSON), n.ReplyRef, n.PhotoFileID, n.StatusMsgID, n.NextAttemptAtMs)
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
		SELECT id, telegram_chat_id, template_id, payload, stream_key, sequence, game_id, COALESCE(reply_ref,0), keyboard, COALESCE(photo_file_id,''), COALESCE(status_msg_id,0)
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
			if err := rows.Scan(&c.id, &c.chatID, &c.templateID, &c.payload, &c.streamKey, &c.sequence, &c.gameID, &c.replyRef, &c.keyboard, &c.photoFileID, &c.statusMsgID); err != nil {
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
	if o.revalidate != nil && !o.revalidate(ctx, c.gameID, c.templateID) {
		_ = o.markCancelled(ctx, c.id)
		o.log.Warn("outbox.cancelled", logx.Event("outbox.cancelled"), logx.Component("outbox"), slog.String("notification_type", c.templateID))
		return
	}
	html, err := o.render(ctx, c.templateID, json.RawMessage(c.payload))
	if err != nil {
		o.log.Error("outbox.render.failed", logx.Event("outbox.failed"), logx.Component("outbox"),
			slog.String("error_kind", logx.SafeErr(err)))
		_ = o.markFailed(ctx, c.id, "bad_payload")
		return
	}
	var kb telegram.InlineKeyboard
	if c.keyboard != "" && c.keyboard != "null" {
		_ = json.Unmarshal([]byte(c.keyboard), &kb)
	}
	sendCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	var msgID int64
	var sendErr error
	if c.photoFileID != "" {
		msgID, sendErr = o.sender.SendPhoto(sendCtx, c.chatID, c.photoFileID, html, kb)
	} else {
		msgID, sendErr = o.sender.SendMessage(sendCtx, c.chatID, html, kb)
	}
	cancel()
	// Record chat delivery state for anonymous messages.
	if o.onDelivered != nil && c.replyRef != 0 {
		o.onDelivered(ctx, c.replyRef, sendErr == nil)
	}
	if sendErr == nil {
		_ = o.markSent(ctx, c.id, msgID)
		o.log.Info("outbox.sent", logx.Event("outbox.sent"), logx.Component("outbox"), slog.String("notification_type", c.templateID))
		o.editChatStatus(ctx, c, "chat.status_sent")
		return
	}
	o.handleSendError(ctx, c, sendErr)
}

// editChatStatus updates the sender's editable status line after a terminal
// delivery outcome for anonymous chat messages.
func (o *Outbox) editChatStatus(ctx context.Context, c claimRecord, templateID string) {
	if c.statusMsgID == 0 {
		return
	}
	// The chat payload carries Text + PhotoFileID; the status template
	// echoes the text and marks the image.
	var src struct {
		Text        string `json:"Text"`
		PhotoFileID string `json:"PhotoFileID"`
		ReplyToText string `json:"ReplyToText"`
	}
	_ = json.Unmarshal([]byte(c.payload), &src)
	dto := map[string]any{"Text": src.Text, "HasPhoto": src.PhotoFileID != "", "ReplyToText": src.ReplyToText, "HasReplyTo": src.ReplyToText != ""}
	dtoJSON, _ := json.Marshal(dto)
	html, err := o.render(ctx, templateID, dtoJSON)
	if err != nil {
		o.log.Debug("outbox.status.render_failed", logx.Event("outbox.failed"), logx.Component("outbox"))
		return
	}
	editCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = o.sender.EditMessage(editCtx, c.chatID, c.statusMsgID, html, nil)
	cancel()
	if err != nil {
		// Editing may fail (message too old, chat cleared) — delivery state
		// is already recorded; nothing else to do.
		o.log.Debug("outbox.status.edit_failed", logx.Event("outbox.failed"), logx.Component("outbox"), slog.String("error_kind", logx.SafeErr(err)))
	}
}

func (o *Outbox) handleSendError(ctx context.Context, c claimRecord, err error) {
	id := c.id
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
		if strings.HasPrefix(c.templateID, "chat.") {
			// Actor-free per spec section 16.3: no sender/receiver identity.
			o.log.Warn("chat.delivery_failed", logx.Event("chat.delivery_failed"), logx.Component("chat"), slog.String("error_kind", logx.SafeErr(err)))
		}
		o.editChatStatus(ctx, c, "chat.status_failed")
	default:
		if attempts+1 >= o.maxAttempts {
			_ = o.markFailed(ctx, id, logx.SafeErr(err))
			o.log.Error("outbox.failed", logx.Event("outbox.failed"), logx.Component("outbox"), slog.String("error_kind", logx.SafeErr(err)))
			if strings.HasPrefix(c.templateID, "chat.") {
				o.log.Warn("chat.delivery_failed", logx.Event("chat.delivery_failed"), logx.Component("chat"), slog.String("error_kind", logx.SafeErr(err)))
			}
			o.editChatStatus(ctx, c, "chat.status_failed")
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

func (o *Outbox) markCancelled(ctx context.Context, id int64) error {
	_, err := o.db.ExecContext(ctx, `UPDATE notifications SET status='CANCELLED', lease_until=NULL, updated_at=? WHERE id=?`, time.Now().UnixMilli(), id)
	return err
}

func (o *Outbox) release(ctx context.Context, id int64) error {
	_, err := o.db.ExecContext(ctx, `UPDATE notifications SET status='PENDING', lease_until=NULL WHERE id=?`, id)
	return err
}

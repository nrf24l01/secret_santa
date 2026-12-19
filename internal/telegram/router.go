package telegram

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-telegram/bot/models"

	"santa/internal/logx"
	"santa/internal/repository"
)

// DBTX is the transaction boundary handlers and services run inside.
type DBTX = repository.DBTX

// User is the trusted identity from an update.
type User struct {
	ID          int64
	Username    string
	DisplayName string
}

// Envelope is the minimal parsed view of an update.
type Envelope struct {
	UpdateID      int64
	MessageID     int64
	CallbackPhoto bool
	Type          string // "message", "callback", or "" (ignored update)
	ChatID        int64
	From          User
	Text          string
	Caption       string // photo caption when the message carries an image
	PhotoFileID   string // largest photo variant when the message carries an image
	CallbackMsgID int64  // message the pressed button is attached to
	CallbackID    string
	CallbackData  string
}

// Handler processes one envelope inside the router's transaction.
type Handler func(ctx context.Context, tx DBTX, env Envelope) error

// Router deduplicates updates transactionally with their side effects.
type Router struct {
	db          *sql.DB
	handler     Handler
	log         *slog.Logger
	afterCommit func(ctx context.Context) error
}

// SetAfterCommit registers a post-commit hook (e.g. flushing buffered
// outbound messages) invoked after each durably processed update.
func (r *Router) SetAfterCommit(fn func(ctx context.Context) error) {
	r.afterCommit = fn
}

// NewRouter builds a router. Log may be nil.
func NewRouter(d *sql.DB, h Handler, log *slog.Logger) *Router {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Router{db: d, handler: h, log: log}
}

// Handle processes one update. Duplicate updates run the handler zero times;
// non-private chats and unsupported update types are acknowledged without
// side effects. A handler failure rolls everything back (redelivery later).
func (r *Router) Handle(ctx context.Context, u models.Update) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("router: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`INSERT INTO processed_updates (update_id, processed_at) VALUES (?, ?) ON CONFLICT DO NOTHING`,
		u.ID, time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("router: dedup: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("router: commit: %w", err)
		}
		return nil // duplicate: already handled durably
	}

	env := envelope(u)
	if env.Type == "" || !isPrivate(u) {
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("router: commit: %w", err)
		}
		return nil
	}
	if err := upsertUser(ctx, tx, env.From); err != nil {
		return fmt.Errorf("router: user upsert: %w", err)
	}
	if err := r.handler(ctx, tx, env); err != nil {
		r.log.Warn("auth.denied", logx.Event("update.handler_failed"), logx.Component("telegram"),
			slog.String("error_kind", logx.SafeErr(err)))
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("router: commit: %w", err)
	}
	if r.afterCommit != nil {
		return r.afterCommit(ctx)
	}
	return nil
}

func isPrivate(u models.Update) bool {
	switch {
	case u.Message != nil:
		return u.Message.Chat.Type == models.ChatTypePrivate
	case u.CallbackQuery != nil:
		if m := u.CallbackQuery.Message.Message; m != nil {
			return m.Chat.Type == models.ChatTypePrivate
		}
	}
	return false
}

func envelope(u models.Update) Envelope {
	switch {
	case u.Message != nil:
		return Envelope{
			UpdateID:    u.ID,
			MessageID:   int64(u.Message.ID),
			Type:        "message",
			ChatID:      u.Message.Chat.ID,
			From:        toUser(u.Message.From),
			Text:        u.Message.Text,
			PhotoFileID: largestPhotoID(u.Message.Photo),
			Caption:     u.Message.Caption,
		}
	case u.CallbackQuery != nil:
		chatID := int64(0)
		photo := false
		if m := u.CallbackQuery.Message.Message; m != nil {
			chatID = m.Chat.ID
			photo = len(m.Photo) > 0
		}
		return Envelope{
			UpdateID:      u.ID,
			Type:          "callback",
			ChatID:        chatID,
			From:          toUser(&u.CallbackQuery.From),
			CallbackID:    u.CallbackQuery.ID,
			CallbackData:  u.CallbackQuery.Data,
			CallbackMsgID: callbackMessageID(u.CallbackQuery),
			CallbackPhoto: photo,
		}
	default:
		return Envelope{UpdateID: u.ID}
	}
}

// callbackMessageID returns the ID of the message the pressed button is
// attached to (0 when unavailable, e.g. inline-mode callbacks).
func callbackMessageID(cb *models.CallbackQuery) int64 {
	if cb == nil || cb.Message.Message == nil {
		return 0
	}
	return int64(cb.Message.Message.ID)
}

// largestPhotoID returns the file ID of the largest photo variant.
func largestPhotoID(photos []models.PhotoSize) string {
	var best models.PhotoSize
	for _, ps := range photos {
		if ps.Width*ps.Height >= best.Width*best.Height {
			best = ps
		}
	}
	return best.FileID
}

func toUser(u *models.User) User {
	if u == nil {
		return User{}
	}
	name := u.FirstName
	if u.LastName != "" {
		name = name + " " + u.LastName
	}
	return User{ID: u.ID, Username: u.Username, DisplayName: name}
}

func upsertUser(ctx context.Context, tx DBTX, u User) error {
	if u.ID == 0 {
		return nil
	}
	now := time.Now().UnixMilli()
	_, err := tx.ExecContext(ctx, `
		INSERT INTO users (telegram_id, username, display_name, created_at, updated_at)
		VALUES (?, NULLIF(?, ''), ?, ?, ?)
		ON CONFLICT (telegram_id) DO UPDATE
		SET username = NULLIF(excluded.username, ''),
		    display_name = excluded.display_name,
		    updated_at = excluded.updated_at`,
		u.ID, u.Username, u.DisplayName, now, now)
	return err
}

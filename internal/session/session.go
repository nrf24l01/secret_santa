// Package session stores persistent input-session state in SQLite.
package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"santa/internal/clock"
)

// State is a typed input-session state (spec section 14).
type State string

// Session states.
const (
	StateIdle                        State = "IDLE"
	StateAwaitingWishlist            State = "AWAITING_WISHLIST"
	StateAwaitingChatToRecipient     State = "AWAITING_CHAT_TO_RECIPIENT"
	StateAwaitingChatToSanta         State = "AWAITING_CHAT_TO_SANTA"
	StateAwaitingChatReply           State = "AWAITING_CHAT_REPLY"
	StateAdminAwaitingGameTitle      State = "ADMIN_AWAITING_GAME_TITLE"
	StateAdminAwaitingRegDeadline    State = "ADMIN_AWAITING_REGISTRATION_DEADLINE"
	StateAdminAwaitingGiftDeadline   State = "ADMIN_AWAITING_GIFT_DEADLINE"
	StateAdminAwaitingTimezone       State = "ADMIN_AWAITING_TIMEZONE"
	StateAdminAwaitingBudget         State = "ADMIN_AWAITING_BUDGET"
	StateAdminAwaitingRules          State = "ADMIN_AWAITING_RULES"
	StateAdminAwaitingBroadcast      State = "ADMIN_AWAITING_BROADCAST"
	StateAdminAwaitingKick           State = "ADMIN_AWAITING_KICK"
	StateAdminAwaitingDrawConfirm    State = "ADMIN_AWAITING_DRAW_CONFIRM"
	StateSuperadminEditRule          State = "SUPERADMIN_EDIT_ASSIGNMENT_RULE"
	StateSuperadminSearchParticipant State = "SUPERADMIN_SEARCH_PARTICIPANT"
)

// Default TTL for input sessions.
const ttl = 30 * time.Minute

// ErrNoSession is returned when no valid session exists.
var ErrNoSession = errors.New("session: no active session")

// Session is one stored input session.
type Session struct {
	UserID    int64
	GameID    int64
	State     State
	Payload   string
	ExpiresAt int64
}

// Store persists sessions.
type Store struct {
	db  *sql.DB
	clk clock.Clock
	log *slog.Logger
}

// NewStore builds the store.
func NewStore(d *sql.DB, clk clock.Clock, log ...*slog.Logger) *Store {
	l := slog.New(slog.DiscardHandler)
	if len(log) > 0 && log[0] != nil {
		l = log[0]
	}
	return &Store{db: d, clk: clk, log: l}
}

// Set stores or replaces the session for a user.
func (s *Store) Set(ctx context.Context, userID int64, state State, payload string, gameID int64) error {
	now := s.clk.Now().UnixMilli()
	exp := s.clk.Now().Add(ttl).UnixMilli()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO user_sessions (user_id, game_id, state, payload, expires_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET game_id=excluded.game_id, state=excluded.state,
			payload=excluded.payload, expires_at=excluded.expires_at, updated_at=excluded.updated_at`,
		userID, gameID, string(state), payload, exp, now)
	if err != nil {
		return fmt.Errorf("session: set: %w", err)
	}
	return nil
}

// Get returns the active session or ErrNoSession.
func (s *Store) Get(ctx context.Context, userID int64) (Session, error) {
	return s.get(ctx, userID, 0)
}

// GetTx returns the active session read through the caller's transaction.
func (s *Store) GetTx(ctx context.Context, q DBTX, userID int64) (Session, error) {
	return s.getOn(ctx, q, userID, 0)
}

// GetScoped returns the active session scoped to a game; a session of
// another game is rejected.
func (s *Store) GetScoped(ctx context.Context, userID, gameID int64) (Session, error) {
	return s.get(ctx, userID, gameID)
}

func (s *Store) get(ctx context.Context, userID, gameID int64) (Session, error) {
	return s.getOn(ctx, s.db, userID, gameID)
}

func (s *Store) getOn(ctx context.Context, q DBTX, userID, gameID int64) (Session, error) {
	row := q.QueryRowContext(ctx,
		`SELECT game_id, state, payload, expires_at FROM user_sessions WHERE user_id = ?`, userID)
	var sess Session
	var state string
	var game *int64
	if err := row.Scan(&game, &state, &sess.Payload, &sess.ExpiresAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, ErrNoSession
		}
		return Session{}, fmt.Errorf("session: get: %w", err)
	}
	if game != nil {
		sess.GameID = *game
	}
	if sess.ExpiresAt <= s.clk.Now().UnixMilli() {
		_, _ = q.ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id = ?`, userID)
		return Session{}, ErrNoSession
	}
	if gameID != 0 && sess.GameID != gameID {
		return Session{}, ErrNoSession
	}
	sess.UserID = userID
	sess.State = State(state)
	return sess, nil
}

// Clear removes the session for a user.
func (s *Store) Clear(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id = ?`, userID)
	return err
}

// ClearTxf removes the session on a caller-provided transaction handle.
func ClearTxf(ctx context.Context, q DBTX, userID int64) error {
	_, err := q.ExecContext(ctx, `DELETE FROM user_sessions WHERE user_id = ?`, userID)
	return err
}

// DBTX is the shared transaction boundary.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// SetTxf stores a session on a caller-provided transaction handle.
func (s *Store) SetTxf(ctx context.Context, q DBTX, userID int64, state State, payload string, gameID int64) error {
	now := s.clk.Now().UnixMilli()
	exp := s.clk.Now().Add(ttl).UnixMilli()
	_, err := q.ExecContext(ctx, `
		INSERT INTO user_sessions (user_id, game_id, state, payload, expires_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET game_id=excluded.game_id, state=excluded.state,
			payload=excluded.payload, expires_at=excluded.expires_at, updated_at=excluded.updated_at`,
		userID, gameID, string(state), payload, exp, now)
	return err
}

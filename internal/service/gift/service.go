// Package gift implements gift readiness and terminal transitions.
package gift

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"santa/internal/clock"
	"santa/internal/domain"
	"santa/internal/logx"
	"santa/internal/telegram"
	"santa/internal/worker"
)

// Stats aggregates readiness (no assignments exposed).
type Stats struct {
	Participants int
	Ready        int
}

// Service owns gift readiness state.
type Service struct {
	db  *sql.DB
	clk clock.Clock
	log *slog.Logger
}

// NewService builds the service.
func NewService(d *sql.DB, clk clock.Clock, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: d, clk: clk, log: log}
}

// SetReady toggles the participant's own gift-ready status.
func (s *Service) SetReady(ctx context.Context, tx repository, participantID int64, ready bool) error {
	var status string
	var giftDeadline int64
	var actorTG int64
	err := tx.QueryRowContext(ctx, `
		SELECT g.status, COALESCE(g.gift_deadline,0), u.telegram_id
		FROM participants p JOIN games g ON g.id=p.game_id JOIN users u ON u.id=p.user_id
		WHERE p.id=?`,
		participantID).Scan(&status, &giftDeadline, &actorTG)
	if err != nil {
		return fmt.Errorf("gift: participant: %w", err)
	}
	if domain.GameStatus(status) != domain.StatusActive {
		return fmt.Errorf("gift: readiness is only tracked in an active game")
	}
	if giftDeadline != 0 && s.clk.Now().UnixMilli() >= giftDeadline {
		return fmt.Errorf("gift: the gift deadline has passed")
	}
	readyInt := 0
	readyAt := any(nil)
	if ready {
		readyInt = 1
		readyAt = s.clk.Now().UnixMilli()
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE participants SET gift_ready=?, gift_ready_at=?, updated_at=? WHERE id=?`,
		readyInt, readyAt, s.clk.Now().UnixMilli(), participantID); err != nil {
		return fmt.Errorf("gift: update: %w", err)
	}
	s.log.Info("gift.ready_changed", logx.Event("gift.ready_changed"), logx.Component("game"), slog.Int64("actor", actorTG), slog.Int64("participant_id", participantID), slog.Bool("ready", ready))
	return nil
}

// Stats returns aggregate readiness counts.
func (s *Service) Stats(ctx context.Context, q repository, gameID int64) (Stats, error) {
	var st Stats
	if err := q.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(gift_ready),0) FROM participants WHERE game_id=? AND status=?`,
		gameID, domain.PartRegistered).Scan(&st.Participants, &st.Ready); err != nil {
		return Stats{}, fmt.Errorf("gift: stats: %w", err)
	}
	return st, nil
}

// CancelGame transitions a non-terminal game to CANCELLED, cancels pending
// notifications, and marks undelivered chat messages cancelled.
func (s *Service) CancelGame(ctx context.Context, q repository, actorID int64, gameID int64) error {
	tx := q
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM games WHERE id=?`, gameID).Scan(&status); err != nil {
		return fmt.Errorf("gift: game: %w", err)
	}
	if domain.GameStatus(status).Terminal() {
		return fmt.Errorf("gift: game is already terminal")
	}
	now := s.clk.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		`UPDATE games SET status=?, finished_at=?, updated_at=? WHERE id=?`,
		domain.StatusCancelled, now, now, gameID); err != nil {
		return err
	}
	// Cancel pending notifications (no longer relevant).
	if _, err := tx.ExecContext(ctx,
		`UPDATE notifications SET status='CANCELLED', updated_at=? WHERE game_id=? AND status IN ('PENDING','PROCESSING')`,
		now, gameID); err != nil {
		return err
	}
	// Mark pending chat messages cancelled; senders are informed generically.
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT m.sender_participant_id, u.telegram_id
		FROM chat_messages m
		JOIN participants p ON p.id = m.sender_participant_id
		JOIN users u ON u.id = p.user_id
		WHERE p.game_id=? AND m.delivery_state='PENDING'`, gameID)
	if err != nil {
		return err
	}
	type inform struct {
		pid, chat int64
	}
	var senders []inform
	for rows.Next() {
		var i inform
		if err := rows.Scan(&i.pid, &i.chat); err != nil {
			rows.Close()
			return err
		}
		senders = append(senders, i)
	}
	rows.Close()
	for _, i := range senders {
		if _, err := worker.Enqueue(ctx, tx, worker.Notification{
			GameID: gameID, TelegramChatID: i.chat, Type: "SYSTEM",
			TemplateID:  "game.cancelled_notice",
			Payload:     []byte(`{}`),
			Idempotency: fmt.Sprintf("game_closed_%d_%d", gameID, i.pid),
			Keyboard:    worker.KB([]telegram.Button{{Text: "Главное меню", Data: "btn:main_menu"}}),
		}); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE chat_messages SET delivery_state='CANCELLED' WHERE delivery_state='PENDING'
		 AND assignment_id IN (SELECT id FROM assignments WHERE game_id=?)`, gameID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE scheduled_events SET status='CANCELLED', processed_at=? WHERE game_id=? AND status='PENDING'`,
		now, gameID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit_log (game_id, action, metadata, created_at) VALUES (?, 'game.cancelled', '{}', ?)`,
		gameID, now); err != nil {
		return err
	}
	s.log.Info("game.state.changed", logx.Event("game.state.changed"), logx.Component("game"), slog.Int64("game_id", gameID), slog.String("to", string(domain.StatusCancelled)))
	return nil
}

// FinishGame transitions an active game to FINISHED and cancels pending
// scheduled events (they can no longer fire a terminal transition).
func (s *Service) FinishGame(ctx context.Context, q repository, actorID int64) error {
	tx := q
	var gameID int64
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT id, status FROM games WHERE status IN ('DRAFT','REGISTRATION','WAITING','ACTIVE') LIMIT 1`).Scan(&gameID, &status); err != nil {
		return fmt.Errorf("gift: no current game")
	}
	if domain.GameStatus(status) != domain.StatusActive {
		return fmt.Errorf("gift: only an active game can be finished")
	}
	now := s.clk.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE games SET status=?, finished_at=?, updated_at=? WHERE id=?`, domain.StatusFinished, now, now, gameID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE scheduled_events SET status='CANCELLED', processed_at=? WHERE game_id=? AND status='PENDING'`, now, gameID); err != nil {
		return err
	}
	// Stop chat/wishlist deliveries for the finished game.
	if _, err := tx.ExecContext(ctx,
		`UPDATE notifications SET status='CANCELLED', updated_at=? WHERE game_id=? AND status IN ('PENDING','PROCESSING') AND type IN ('CHAT','WISHLIST')`,
		now, gameID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE chat_messages SET delivery_state='CANCELLED' WHERE delivery_state='PENDING'
		 AND assignment_id IN (SELECT id FROM assignments WHERE game_id=?)`, gameID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_log (actor_telegram_id, game_id, action, metadata, created_at) VALUES (NULLIF(?,0), ?, 'game.finished', '{}', ?)`, actorID, gameID, now); err != nil {
		return err
	}
	s.log.Info("game.state.changed", logx.Event("game.state.changed"), logx.Component("game"), slog.Int64("game_id", gameID), slog.Int64("actor", actorID), slog.String("to", string(domain.StatusFinished)))
	return nil
}

// repository is the transaction boundary used by the service.
type repository interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

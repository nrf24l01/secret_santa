// Package registration implements membership lifecycle.
package registration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"

	"santa/internal/clock"
	"santa/internal/domain"
	"santa/internal/logx"
	"santa/internal/repository"
	"santa/internal/telegram"
	"santa/internal/worker"
)

// User is the display identity of an actor (never used for authorization).
type User struct {
	TelegramID  int64
	DisplayName string
	Username    string
}

// Result reports the outcome of a membership operation.
type Result struct {
	ParticipantID     int64
	Status            domain.ParticipantStatus
	Rejoined          bool
	AlreadyRegistered bool
}

// Service owns registration flows.
type Service struct {
	db     *sql.DB
	clk    clock.Clock
	admins []int64 // deduplicated union of admin and super-admin IDs
	log    *slog.Logger
}

// NewService builds the service. admins must already be deduplicated.
func NewService(d *sql.DB, clk clock.Clock, admins []int64, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: d, clk: clk, admins: admins, log: log}

}

// participant is a membership row.
type participant struct {
	id     int64
	status domain.ParticipantStatus
}

func (s *Service) participantOf(ctx context.Context, tx repository.DBTX, userID, gameID int64) (participant, bool, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT id, status FROM participants WHERE game_id=? AND user_id=?`, gameID, userID)
	var p participant
	var st string
	err := row.Scan(&p.id, &st)
	if err != nil {
		return participant{}, false, nil
	}
	p.status = domain.ParticipantStatus(st)
	return p, true, nil
}

func (s *Service) registeredCount(ctx context.Context, tx repository.DBTX, gameID int64) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM participants WHERE game_id=? AND status=?`, gameID, domain.PartRegistered).Scan(&n)
	return n, err
}

// Join registers the user or rejoins a withdrawn participant.
func (s *Service) Join(ctx context.Context, tx repository.DBTX, u User, userID, gameID int64) (Result, error) {
	game, err := currentGame(ctx, tx)
	if err != nil {
		return Result{}, err
	}
	if game.ID != gameID {
		return Result{}, fmt.Errorf("registration: game is not current")
	}
	if game.Status != domain.StatusRegistration {
		return Result{}, fmt.Errorf("registration: registration is not open")
	}
	if game.RegistrationDeadline != 0 && s.clk.Now().UnixMilli() >= game.RegistrationDeadline {
		return Result{}, fmt.Errorf("registration: deadline has passed")
	}
	existing, found, err := s.participantOf(ctx, tx, userID, gameID)
	if err != nil {
		return Result{}, err
	}
	now := s.clk.Now().UnixMilli()
	if found {
		switch existing.status {
		case domain.PartRegistered:
			return Result{ParticipantID: existing.id, Status: existing.status, AlreadyRegistered: true}, nil
		case domain.PartExcluded:
			return Result{}, fmt.Errorf("registration: participation was revoked by an administrator")
		case domain.PartWithdrawn:
			var newVer int64
			if err := tx.QueryRowContext(ctx, `
				UPDATE participants SET status=?, registered_at=?, updated_at=?,
				membership_version=membership_version+1 WHERE id=?
				RETURNING membership_version`,
				domain.PartRegistered, now, now, existing.id).Scan(&newVer); err != nil {
				return Result{}, err
			}
			count, _ := s.registeredCount(ctx, tx, gameID)
			if err := s.notifyAdmins(ctx, tx, gameID, "admin.participant_rejoined", AdminParticipantDTO{
				Name: u.DisplayName, Username: u.Username, Count: count,
			}, fmt.Sprintf("rejoin_%d_%d_%d", gameID, existing.id, newVer)); err != nil {
				return Result{}, err
			}
			s.log.Info("registration.rejoined", logx.Event("registration.rejoined"), logx.Component("registration"), slog.Int64("actor", u.TelegramID), slog.Int64("participant_id", existing.id), slog.Int("roster_size", count))
			return Result{ParticipantID: existing.id, Status: domain.PartRegistered, Rejoined: true}, nil
		}
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO participants (game_id, user_id, status, registered_at, membership_version, updated_at)
		VALUES (?, ?, ?, ?, 1, ?)`, gameID, userID, domain.PartRegistered, now, now)
	if err != nil {
		return Result{}, err
	}
	pid, _ := res.LastInsertId()
	if _, err := tx.ExecContext(ctx, `UPDATE games SET roster_version=roster_version+1 WHERE id=?`, gameID); err != nil {
		return Result{}, err
	}
	count, _ := s.registeredCount(ctx, tx, gameID)
	if err := s.notifyAdmins(ctx, tx, gameID, "admin.participant_joined", AdminParticipantDTO{
		Name: u.DisplayName, Username: u.Username, Count: count,
	}, fmt.Sprintf("join_%d_%d", gameID, pid)); err != nil {
		return Result{}, err
	}
	s.log.Info("registration.joined", logx.Event("registration.joined"), logx.Component("registration"), slog.Int64("actor", u.TelegramID), slog.Int64("participant_id", pid), slog.Int("roster_size", count))
	return Result{ParticipantID: pid, Status: domain.PartRegistered}, nil
}

// Decline is a no-op for unregistered users (idempotent refusal path).
func (s *Service) Decline(ctx context.Context, tx repository.DBTX, userID, gameID int64) (bool, error) {
	p, found, err := s.participantOf(ctx, tx, userID, gameID)
	if err != nil {
		return false, err
	}
	return found && p.status == domain.PartRegistered, nil
}

// Withdraw moves a registered participant to WITHDRAWN during registration.
func (s *Service) Withdraw(ctx context.Context, tx repository.DBTX, userID, gameID int64) (Result, error) {
	game, err := currentGame(ctx, tx)
	if err != nil {
		return Result{}, err
	}
	if game.ID != gameID {
		return Result{}, fmt.Errorf("registration: game is not current")
	}
	if game.Status != domain.StatusRegistration {
		return Result{}, fmt.Errorf("registration: withdrawal is only possible during registration")
	}
	if game.RegistrationDeadline != 0 && s.clk.Now().UnixMilli() >= game.RegistrationDeadline {
		return Result{}, fmt.Errorf("registration: deadline has passed")
	}
	p, found, err := s.participantOf(ctx, tx, userID, gameID)
	if err != nil {
		return Result{}, err
	}
	if !found || p.status != domain.PartRegistered {
		return Result{}, fmt.Errorf("registration: not registered")
	}
	now := s.clk.Now().UnixMilli()
	var newVerW int64
	if err := tx.QueryRowContext(ctx, `
		UPDATE participants SET status=?, updated_at=?, membership_version=membership_version+1 WHERE id=?
		RETURNING membership_version`,
		domain.PartWithdrawn, now, p.id).Scan(&newVerW); err != nil {
		return Result{}, err
	}
	count, _ := s.registeredCount(ctx, tx, gameID)
	if err := s.notifyAdmins(ctx, tx, gameID, "admin.participant_left", AdminParticipantDTO{
		Name: displayName(ctx, tx, userID), Count: count,
	}, fmt.Sprintf("withdraw_%d_%d_%d", gameID, p.id, newVerW)); err != nil {
		return Result{}, err
	}
	s.log.Info("registration.withdrawn", logx.Event("registration.withdrawn"), logx.Component("registration"), slog.Int64("actor", s.actorTG(ctx, tx, userID)), slog.Int64("participant_id", p.id), slog.Int("roster_size", count))
	return Result{ParticipantID: p.id, Status: domain.PartWithdrawn}, nil
}

// Exclude administratively removes a participant before the draw.
func (s *Service) Exclude(ctx context.Context, tx repository.DBTX, userID, gameID int64) error {
	game, err := currentGame(ctx, tx)
	if err != nil {
		return err
	}
	if game.ID != gameID {
		return fmt.Errorf("registration: game is not current")
	}
	if game.Status == domain.StatusActive || game.Status.Terminal() {
		return fmt.Errorf("registration: exclusion is only possible before the draw")
	}
	p, found, err := s.participantOf(ctx, tx, userID, gameID)
	if err != nil || !found {
		return fmt.Errorf("registration: participant not found")
	}
	now := s.clk.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		UPDATE participants SET status=?, updated_at=?, membership_version=membership_version+1 WHERE id=?`,
		domain.PartExcluded, now, p.id); err != nil {
		return err
	}
	s.log.Info("registration.excluded", logx.Event("registration.excluded"), logx.Component("registration"), slog.Int64("participant_id", p.id))
	return nil
}

// Reinstate returns an excluded participant to registered status.
func (s *Service) Reinstate(ctx context.Context, tx repository.DBTX, userID, gameID int64) error {
	game, err := currentGame(ctx, tx)
	if err != nil {
		return err
	}
	if game.ID != gameID {
		return fmt.Errorf("registration: game is not current")
	}
	if game.Status == domain.StatusActive || game.Status.Terminal() {
		return fmt.Errorf("registration: reinstatement is only possible before the draw")
	}
	p, found, err := s.participantOf(ctx, tx, userID, gameID)
	if err != nil || !found {
		return fmt.Errorf("registration: participant not found")
	}
	now := s.clk.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		UPDATE participants SET status=?, registered_at=?, updated_at=?, membership_version=membership_version+1 WHERE id=?`,
		domain.PartRegistered, now, now, p.id); err != nil {
		return err
	}
	return nil
}

// notifyAdmins enqueues one notification per configured admin chat.
func (s *Service) notifyAdmins(ctx context.Context, tx repository.DBTX, gameID int64, templateID string, dto AdminParticipantDTO, idempotency string) error {
	payload, err := marshalDTO(dto)
	if err != nil {
		return err
	}
	kb := worker.KB(
		[]telegram.Button{{Text: "Список участников", Data: "adm:participants"}},
	)
	for _, chatID := range s.admins {
		if _, err := worker.Enqueue(ctx, tx, worker.Notification{
			GameID: gameID, TelegramChatID: chatID, Type: "MEMBERSHIP", TemplateID: templateID,
			Payload: payload, Idempotency: idempotency + "_" + fmt.Sprint(chatID),
			Keyboard: kb,
		}); err != nil {
			return err
		}
	}
	return nil
}

// AdminParticipantDTO is the payload for admin membership notifications.
type AdminParticipantDTO struct {
	Name     string
	Username string
	Count    int
}

// marshalDTO serializes a template DTO payload.
func marshalDTO(dto AdminParticipantDTO) ([]byte, error) {
	b, err := json.Marshal(dto)
	if err != nil {
		return nil, fmt.Errorf("registration: payload: %w", err)
	}
	return b, nil
}

// actorTG resolves the Telegram ID of an internal user ID for logging.
func (s *Service) actorTG(ctx context.Context, tx repository.DBTX, userID int64) int64 {
	var tg int64
	_ = tx.QueryRowContext(ctx, `SELECT telegram_id FROM users WHERE id=?`, userID).Scan(&tg)
	return tg
}

func displayName(ctx context.Context, tx repository.DBTX, userID int64) string {
	var name string
	_ = tx.QueryRowContext(ctx, `SELECT display_name FROM users WHERE id=?`, userID).Scan(&name)
	return name
}

func currentGame(ctx context.Context, tx repository.DBTX) (domain.Game, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT id, status, COALESCE(registration_deadline,0) FROM games
		WHERE status IN ('DRAFT','REGISTRATION','WAITING','ACTIVE') LIMIT 1`)
	var g domain.Game
	var st string
	if err := row.Scan(&g.ID, &st, &g.RegistrationDeadline); err != nil {
		return domain.Game{}, fmt.Errorf("registration: no current game")
	}
	g.Status = domain.GameStatus(st)
	return g, nil
}

package game

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/domain"
	"santa/internal/logx"
	"santa/internal/repository"
)

// Service owns game lifecycle and settings.
type Service struct {
	db  *db.DB
	clk clock.Clock
	log *slog.Logger
}

// NewService builds the game service.
func NewService(d *db.DB, clk clock.Clock, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: d, clk: clk, log: log}
}

func (s *Service) nowMillis() int64 { return s.clk.Now().UnixMilli() }

// CreateGame starts a new DRAFT game; only one non-terminal game may exist.
func (s *Service) CreateGame(ctx context.Context, q repository.DBTX, actorID int64, title string) (domain.Game, error) {
	if title == "" {
		title = "Тайный Санта"
	}
	now := s.nowMillis()
	res, err := q.ExecContext(ctx, `
		INSERT INTO games (title, status, timezone, created_by, created_at, updated_at)
		VALUES (?, ?, 'UTC', ?, ?, ?)`, title, domain.StatusDraft, actorID, now, now)
	if err != nil {
		return domain.Game{}, fmt.Errorf("game: create: %w", err)
	}
	id, _ := res.LastInsertId()
	if _, err := q.ExecContext(ctx, `INSERT INTO audit_log (actor_telegram_id, game_id, action, metadata, created_at) VALUES (?, ?, 'game.created', '{}', ?)`, actorID, id, now); err != nil {
		return domain.Game{}, err
	}
	s.log.Info("game.created", logx.Event("game.created"), logx.Component("game"), slog.Int64("game_id", id), slog.Int64("actor", actorID))
	return s.Get(ctx, q, id)
}

// Get returns a game by ID.
func (s *Service) Get(ctx context.Context, q repository.DBTX, id int64) (domain.Game, error) {
	return scanGame(q.QueryRowContext(ctx, `SELECT `+gameCols+` FROM games WHERE id = ?`, id))
}

// CurrentGame returns the single non-terminal game, if any.
func (s *Service) CurrentGame(ctx context.Context, q repository.DBTX) (domain.Game, error) {
	return scanGame(q.QueryRowContext(ctx, `SELECT `+gameCols+` FROM games WHERE status IN ('DRAFT','REGISTRATION','WAITING','ACTIVE') LIMIT 1`))
}

const gameCols = `id, title, status, timezone, COALESCE(registration_deadline,0), COALESCE(gift_deadline,0), budget, rules,
	registration_schedule_version, gift_schedule_version, constraint_version, roster_version, settings_version,
	COALESCE(created_by,0), created_at, updated_at, COALESCE(started_at,0), COALESCE(finished_at,0)`

func scanGame(row interface{ Scan(...any) error }) (domain.Game, error) {
	var g domain.Game
	var status string
	err := row.Scan(&g.ID, &g.Title, &status, &g.Timezone, &g.RegistrationDeadline, &g.GiftDeadline,
		&g.Budget, &g.Rules, &g.RegistrationScheduleVersion, &g.GiftScheduleVersion, &g.ConstraintVersion,
		&g.RosterVersion, &g.SettingsVersion, &g.CreatedBy, &g.CreatedAt, &g.UpdatedAt, &g.StartedAt, &g.FinishedAt)
	if err != nil {
		return domain.Game{}, fmt.Errorf("game: not found")
	}
	g.Status = domain.GameStatus(status)
	return g, nil
}

// SetTitle updates the game title.
func (s *Service) SetTitle(ctx context.Context, q repository.DBTX, gameID int64, title string) error {
	return s.updateGame(ctx, q, gameID, func(g domain.Game) error {
		if title == "" {
			return fmt.Errorf("game: title must not be empty")
		}
		_, err := q.ExecContext(ctx, `UPDATE games SET title=?, settings_version=settings_version+1, updated_at=? WHERE id=?`, title, s.nowMillis(), gameID)
		return err
	})
}

// SetBudget updates the gift budget (free text).
func (s *Service) SetBudget(ctx context.Context, q repository.DBTX, gameID int64, budget string) error {
	return s.updateGame(ctx, q, gameID, func(g domain.Game) error {
		_, err := q.ExecContext(ctx, `UPDATE games SET budget=?, settings_version=settings_version+1, updated_at=? WHERE id=?`, budget, s.nowMillis(), gameID)
		return err
	})
}

// SetRules updates the additional rules (free text).
func (s *Service) SetRules(ctx context.Context, q repository.DBTX, gameID int64, rules string) error {
	return s.updateGame(ctx, q, gameID, func(g domain.Game) error {
		_, err := q.ExecContext(ctx, `UPDATE games SET rules=?, settings_version=settings_version+1, updated_at=? WHERE id=?`, rules, s.nowMillis(), gameID)
		return err
	})
}

// SetTimezone updates the display timezone.
func (s *Service) SetTimezone(ctx context.Context, q repository.DBTX, gameID int64, tz string) error {
	return s.updateGame(ctx, q, gameID, func(g domain.Game) error {
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("game: unknown timezone")
		}
		_, err := q.ExecContext(ctx, `UPDATE games SET timezone=?, settings_version=settings_version+1, updated_at=? WHERE id=?`, tz, s.nowMillis(), gameID)
		return err
	})
}

// SetRegistrationDeadline sets the registration deadline (absolute instant).
func (s *Service) SetRegistrationDeadline(ctx context.Context, q repository.DBTX, gameID int64, t time.Time) error {
	return s.updateGame(ctx, q, gameID, func(g domain.Game) error {
		if g.GiftDeadline != 0 && t.UnixMilli() >= g.GiftDeadline {
			return fmt.Errorf("game: registration deadline must be before gift deadline")
		}
		_, err := q.ExecContext(ctx, `
			UPDATE games SET registration_deadline=?, registration_schedule_version=registration_schedule_version+1,
			settings_version=settings_version+1, updated_at=? WHERE id=?`, t.UnixMilli(), s.nowMillis(), gameID)
		if err != nil {
			return err
		}
		return s.Reschedule(ctx, q, gameID)
	})
}

// SetGiftDeadline sets the gift deadline; future values only after the draw.
func (s *Service) SetGiftDeadline(ctx context.Context, q repository.DBTX, gameID int64, t time.Time) error {
	return s.updateGame(ctx, q, gameID, func(g domain.Game) error {
		giftMillis := t.UnixMilli()
		if g.RegistrationDeadline != 0 && giftMillis <= g.RegistrationDeadline {
			return fmt.Errorf("game: gift deadline must be strictly later than registration deadline")
		}
		if g.Status == domain.StatusActive && giftMillis <= s.nowMillis() {
			return fmt.Errorf("game: gift deadline must be in the future after the draw")
		}
		_, err := q.ExecContext(ctx, `
			UPDATE games SET gift_deadline=?, gift_schedule_version=gift_schedule_version+1,
			settings_version=settings_version+1, updated_at=? WHERE id=?`, giftMillis, s.nowMillis(), gameID)
		if err != nil {
			return err
		}
		return s.Reschedule(ctx, q, gameID)
	})
}

// SetDeadlines sets both deadlines atomically.
func (s *Service) SetDeadlines(ctx context.Context, q repository.DBTX, gameID int64, reg, gift time.Time) error {
	if !gift.After(reg) {
		return fmt.Errorf("game: gift deadline must be strictly later than registration deadline")
	}
	g, err := s.Get(ctx, q, gameID)
	if err != nil {
		return err
	}
	if err := s.SetGiftDeadline(ctx, q, gameID, gift); err != nil {
		return err
	}
	if err := s.SetRegistrationDeadline(ctx, q, gameID, reg); err != nil {
		// roll back the gift change to keep ordering valid
		_ = s.updateGameRaw(ctx, q, gameID, `UPDATE games SET gift_deadline=?, gift_schedule_version=gift_schedule_version-1 WHERE id=?`, g.GiftDeadline, gameID)
		return err
	}
	return nil
}

func (s *Service) updateGameRaw(ctx context.Context, q repository.DBTX, gameID int64, query string, args ...any) error {
	_, err := q.ExecContext(ctx, query, args...)
	return err
}

// updateGame runs a mutation and bumps updated_at; used by simple setters.
func (s *Service) updateGame(ctx context.Context, q repository.DBTX, gameID int64, fn func(domain.Game) error) error {
	if _, err := s.Get(ctx, q, gameID); err != nil {
		return err
	}
	return fn(s.mustGet(ctx, q, gameID))
}

func (s *Service) mustGet(ctx context.Context, q repository.DBTX, id int64) domain.Game {
	g, _ := s.Get(ctx, q, id)
	return g
}

// OpenRegistration opens (or reopens) registration.
func (s *Service) OpenRegistration(ctx context.Context, q repository.DBTX, actorID int64) error {
	g, err := s.CurrentGame(ctx, q)
	if err != nil {
		return err
	}
	now := s.nowMillis()
	if g.RegistrationDeadline == 0 || g.GiftDeadline == 0 {
		return fmt.Errorf("game: deadlines must be configured before opening registration")
	}
	if g.RegistrationDeadline <= now {
		return fmt.Errorf("game: registration deadline must be in the future")
	}
	switch g.Status {
	case domain.StatusDraft, domain.StatusWaiting:
	case domain.StatusRegistration:
		return fmt.Errorf("game: registration is already open")
	default:
		return fmt.Errorf("game: cannot open registration in state %s", g.Status)
	}
	if _, err := q.ExecContext(ctx, `
		UPDATE games SET status=?, registration_schedule_version=registration_schedule_version+1, updated_at=? WHERE id=?`,
		domain.StatusRegistration, now, g.ID); err != nil {
		return err
	}
	if err := s.Reschedule(ctx, q, g.ID); err != nil {
		return err
	}
	s.log.Info("game.state.changed", logx.Event("game.state.changed"), logx.Component("game"), slog.Int64("game_id", g.ID), slog.String("to", string(domain.StatusRegistration)))
	return nil
}

// CloseRegistration closes registration without starting the draw.
func (s *Service) CloseRegistration(ctx context.Context, q repository.DBTX, actorID int64) error {
	g, err := s.CurrentGame(ctx, q)
	if err != nil {
		return err
	}
	if g.Status != domain.StatusRegistration {
		return fmt.Errorf("game: registration is not open")
	}
	if _, err := q.ExecContext(ctx, `UPDATE games SET status=?, updated_at=? WHERE id=?`, domain.StatusWaiting, s.nowMillis(), g.ID); err != nil {
		return err
	}
	s.log.Info("game.state.changed", logx.Event("game.state.changed"), logx.Component("game"), slog.Int64("game_id", g.ID), slog.String("to", string(domain.StatusWaiting)))
	return nil
}

// MarkDrawn transitions WAITING (or REGISTRATION, early draw) to ACTIVE.
func (s *Service) MarkDrawn(ctx context.Context, q repository.DBTX) error {
	g, err := s.CurrentGame(ctx, q)
	if err != nil {
		return err
	}
	if g.Status != domain.StatusWaiting && g.Status != domain.StatusRegistration {
		return fmt.Errorf("game: draw is only possible before the game is active")
	}
	_, err = q.ExecContext(ctx, `UPDATE games SET status=?, started_at=?, updated_at=? WHERE id=?`, domain.StatusActive, s.nowMillis(), s.nowMillis(), g.ID)
	return err
}

// Finish ends an active game.
func (s *Service) Finish(ctx context.Context, q repository.DBTX, actorID int64) error {
	g, err := s.CurrentGame(ctx, q)
	if err != nil {
		return err
	}
	if g.Status != domain.StatusActive {
		return fmt.Errorf("game: only an active game can be finished")
	}
	if _, err := q.ExecContext(ctx, `UPDATE games SET status=?, finished_at=?, updated_at=? WHERE id=?`, domain.StatusFinished, s.nowMillis(), s.nowMillis(), g.ID); err != nil {
		return err
	}
	s.log.Info("game.state.changed", logx.Event("game.state.changed"), logx.Component("game"), slog.Int64("game_id", g.ID), slog.String("to", string(domain.StatusFinished)))
	return nil
}

// Cancel cancels any non-terminal game.
func (s *Service) Cancel(ctx context.Context, q repository.DBTX, actorID int64) error {
	g, err := s.CurrentGame(ctx, q)
	if err != nil {
		return err
	}
	if !g.Status.NonTerminal() {
		return fmt.Errorf("game: game is already terminal")
	}
	if _, err := q.ExecContext(ctx, `UPDATE games SET status=?, finished_at=?, updated_at=? WHERE id=?`, domain.StatusCancelled, s.nowMillis(), s.nowMillis(), g.ID); err != nil {
		return err
	}
	s.log.Info("game.state.changed", logx.Event("game.state.changed"), logx.Component("game"), slog.Int64("game_id", g.ID), slog.String("to", string(domain.StatusCancelled)))
	return nil
}

// JoinCheck validates that registration is open and its deadline has not
// passed, enforced directly against the clock (spec section 5).
func (s *Service) JoinCheck(ctx context.Context, q repository.DBTX) error {
	g, err := s.CurrentGame(ctx, q)
	if err != nil {
		return fmt.Errorf("game: no current game")
	}
	if g.Status != domain.StatusRegistration {
		return fmt.Errorf("game: registration is not open")
	}
	if g.RegistrationDeadline != 0 && s.nowMillis() >= g.RegistrationDeadline {
		return fmt.Errorf("game: registration deadline has passed")
	}
	return nil
}

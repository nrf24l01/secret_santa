package game

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"santa/internal/domain"
	"santa/internal/logx"
	"santa/internal/repository"
	"santa/internal/telegram"
	"santa/internal/worker"
)

// Scheduled event types (spec section 10).
const (
	EventRegReminder24h   = "REG_REMINDER_24H"
	EventRegReminder1h    = "REG_REMINDER_1H"
	EventRegClosed        = "REG_CLOSED"
	EventGiftReminder7d   = "GIFT_REMINDER_7D"
	EventGiftReminder3d   = "GIFT_REMINDER_3D"
	EventGiftReminder24h  = "GIFT_REMINDER_24H"
	EventGiftReminder3h   = "GIFT_REMINDER_3H"
	EventGiftDeadlineDone = "GIFT_DEADLINE_REACHED"
)

// catchUpWindow bounds stale reminders: scheduled_at older than this is
// skipped (obsolete) rather than delivered.
const catchUpWindow = time.Hour

// AdminNotifier enqueues notifications to administrators at event time.
// Wired by the application; must never block or fail the transition.
type AdminNotifier func(ctx context.Context, gameID int64, templateID string, payload string, idempotency string)

// ensureSchedules creates pending reminder events for the current settings,
// skipping thresholds that have already elapsed.
func (s *Service) ensureSchedules(ctx context.Context, q repository.DBTX, gameID int64) error {
	g, err := s.Get(ctx, q, gameID)
	if err != nil {
		return err
	}
	now := s.nowMillis()
	if err := s.ensureReg(ctx, q, g, now); err != nil {
		return err
	}
	return s.ensureGift(ctx, q, g, now)
}

func (s *Service) ensureReg(ctx context.Context, q repository.DBTX, g domain.Game, now int64) error {
	if g.RegistrationDeadline == 0 {
		return nil
	}
	dl := g.RegistrationDeadline
	thresholds := []struct {
		typ string
		off time.Duration
	}{
		{EventRegReminder24h, 24 * time.Hour},
		{EventRegReminder1h, time.Hour},
		{EventRegClosed, 0},
	}
	for _, th := range thresholds {
		at := dl - th.off.Milliseconds()
		if at <= now && th.off > 0 {
			continue // threshold already elapsed
		}
		if _, err := q.ExecContext(ctx, `
			INSERT INTO scheduled_events (game_id, event_type, schedule_version, scheduled_at, status)
			VALUES (?, ?, ?, ?, 'PENDING')
			ON CONFLICT (game_id, event_type, schedule_version, scheduled_at) DO NOTHING`,
			g.ID, th.typ, g.RegistrationScheduleVersion, at); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) ensureGift(ctx context.Context, q repository.DBTX, g domain.Game, now int64) error {
	if g.GiftDeadline == 0 {
		return nil
	}
	dl := g.GiftDeadline
	thresholds := []struct {
		typ string
		off time.Duration
	}{
		{EventGiftReminder7d, 7 * 24 * time.Hour},
		{EventGiftReminder3d, 3 * 24 * time.Hour},
		{EventGiftReminder24h, 24 * time.Hour},
		{EventGiftReminder3h, 3 * time.Hour},
		{EventGiftDeadlineDone, 0},
	}
	for _, th := range thresholds {
		at := dl - th.off.Milliseconds()
		if at <= now && th.off > 0 {
			continue
		}
		if _, err := q.ExecContext(ctx, `
			INSERT INTO scheduled_events (game_id, event_type, schedule_version, scheduled_at, status)
			VALUES (?, ?, ?, ?, 'PENDING')
			ON CONFLICT (game_id, event_type, schedule_version, scheduled_at) DO NOTHING`,
			g.ID, th.typ, g.GiftScheduleVersion, at); err != nil {
			return err
		}
	}
	return nil
}

// Reschedule cancels events of stale schedule versions and recreates them
// for the current versions. Called after deadline changes.
func (s *Service) Reschedule(ctx context.Context, q repository.DBTX, gameID int64) error {
	g, err := s.Get(ctx, q, gameID)
	if err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `
		UPDATE scheduled_events SET status='CANCELLED', processed_at=?
		WHERE game_id=? AND status='PENDING' AND (
			(event_type LIKE 'REG_%' AND schedule_version < ?) OR
			(event_type LIKE 'GIFT_%' AND schedule_version < ?))`,
		s.nowMillis(), gameID, g.RegistrationScheduleVersion, g.GiftScheduleVersion); err != nil {
		return err
	}
	return s.ensureSchedules(ctx, q, gameID)
}

// ProcessDueEvents processes every due scheduled event exactly once.
// The caller owns the transaction.
func (s *Service) ProcessDueEvents(ctx context.Context, q repository.DBTX) error {
	now := s.nowMillis()
	rows, err := q.QueryContext(ctx, `
		SELECT id, game_id, event_type, schedule_version, scheduled_at
		FROM scheduled_events WHERE status='PENDING' AND scheduled_at <= ? ORDER BY scheduled_at`, now)
	if err != nil {
		return err
	}
	type ev struct {
		id   int64
		game int64
		typ  string
		ver  int64
		at   int64
	}
	var due []ev
	err = func() error {
		defer rows.Close()
		for rows.Next() {
			var e ev
			if err := rows.Scan(&e.id, &e.game, &e.typ, &e.ver, &e.at); err != nil {
				return err
			}
			due = append(due, e)
		}
		return rows.Err()
	}()
	if err != nil {
		return err
	}
	for _, e := range due {
		if err := s.processEvent(ctx, q, e.id, e.game, e.typ, e.ver, e.at); err != nil {
			s.log.Warn("scheduler.event.failed", logx.Event("scheduler.event.failed"), logx.Component("scheduler"),
				slog.String("event_type", e.typ), slog.String("error_kind", logx.SafeErr(err)))
			// leave PENDING for retry
		}
	}
	return nil
}

func (s *Service) processEvent(ctx context.Context, q repository.DBTX, evID, gameID int64, typ string, version, scheduledAt int64) error {
	g, err := s.Get(ctx, q, gameID)
	if err != nil {
		return err
	}
	// Version check: an obsolete event is cancelled, never processed.
	if typ == EventRegClosed || typ == EventRegReminder24h || typ == EventRegReminder1h {
		if version != g.RegistrationScheduleVersion {
			return s.cancelEvent(ctx, q, evID)
		}
	} else {
		if version != g.GiftScheduleVersion {
			return s.cancelEvent(ctx, q, evID)
		}
	}
	// Obsolete reminders are skipped, transitions always processed.
	if !isTransition(typ) && scheduledAt < s.nowMillis()-catchUpWindow.Milliseconds() {
		return s.completeEvent(ctx, q, evID)
	}
	switch typ {
	case EventRegClosed:
		if g.Status == domain.StatusRegistration && g.RegistrationDeadline != 0 && s.nowMillis() >= g.RegistrationDeadline {
			if err := s.CloseRegistration(ctx, q, 0); err != nil {
				return err
			}
			if err := s.notifyRegistered(ctx, q, g, "game.closed", fmt.Sprintf(`{"Title":%q}`, g.Title), "reg_closed_"+fmt.Sprint(gameID)+"_"+fmt.Sprint(version)); err != nil {
				return err
			}
			var notifCount int
			_ = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications WHERE idempotency_key LIKE ?`, "reg_rem_"+typ+"_"+fmt.Sprint(gameID)+"_"+fmt.Sprint(version)+"%").Scan(&notifCount)
			s.log.Info("scheduler.event.processed", logx.Event("scheduler.event.processed"), logx.Component("scheduler"), slog.String("event_type", typ), slog.Int64("game_id", gameID), slog.Int("notifications", notifCount))
		}
	case EventGiftDeadlineDone:
		switch g.Status {
		case domain.StatusActive:
			if g.GiftDeadline != 0 && s.nowMillis() >= g.GiftDeadline {
				if err := s.Finish(ctx, q, 0); err != nil {
					return err
				}
				if err := s.notifyRegistered(ctx, q, g, "game.finished_notice", fmt.Sprintf(`{"Title":%q}`, g.Title), "gift_done_"+fmt.Sprint(gameID)+"_"+fmt.Sprint(version)); err != nil {
					return err
				}
			}
		case domain.StatusRegistration, domain.StatusWaiting, domain.StatusDraft:
			if g.GiftDeadline != 0 && s.nowMillis() >= g.GiftDeadline {
				if err := s.Cancel(ctx, q, 0); err != nil {
					return err
				}
				if err := s.notifyRegistered(ctx, q, g, "game.cancelled_notice", fmt.Sprintf(`{"Title":%q}`, g.Title), "gift_cancel_"+fmt.Sprint(gameID)+"_"+fmt.Sprint(version)); err != nil {
					return err
				}
			}
		case domain.StatusFinished, domain.StatusCancelled:
			// already terminal
		}
	case EventRegReminder24h, EventRegReminder1h:
		// Reminders for registered participants only make sense while open.
		if g.Status == domain.StatusRegistration {
			if err := s.notifyRegistered(ctx, q, g, "reminders.registration",
				fmt.Sprintf(`{"Deadline":%d,"Timezone":%q}`, g.RegistrationDeadline, g.Timezone),
				"reg_rem_"+typ+"_"+fmt.Sprint(gameID)+"_"+fmt.Sprint(version)); err != nil {
				return err
			}
		}
	case EventGiftReminder7d, EventGiftReminder3d, EventGiftReminder24h, EventGiftReminder3h:
		// Never before the draw; only not-ready participants.
		if g.Status == domain.StatusActive {
			if err := s.notifyNotReady(ctx, q, g, "reminders.gift_deadline",
				fmt.Sprintf(`{"Deadline":%d,"Timezone":%q}`, g.GiftDeadline, g.Timezone),
				"gift_rem_"+typ+"_"+fmt.Sprint(gameID)+"_"+fmt.Sprint(version)); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("scheduler: unknown event type")
	}
	return s.completeEvent(ctx, q, evID)
}

func isTransition(typ string) bool {
	return typ == EventRegClosed || typ == EventGiftDeadlineDone
}

func (s *Service) cancelEvent(ctx context.Context, q repository.DBTX, id int64) error {
	s.log.Debug("scheduler.event.skipped", logx.Event("scheduler.event.skipped"), logx.Component("scheduler"), slog.Int64("event_id", id), slog.String("reason", "stale_schedule_version"))
	_, err := q.ExecContext(ctx, `UPDATE scheduled_events SET status='CANCELLED', processed_at=? WHERE id=?`, s.nowMillis(), id)
	return err
}

func (s *Service) completeEvent(ctx context.Context, q repository.DBTX, id int64) error {
	_, err := q.ExecContext(ctx, `UPDATE scheduled_events SET status='DONE', processed_at=? WHERE id=? AND status='PENDING'`, s.nowMillis(), id)
	return err
}

// notifyRegistered enqueues a notification for every registered participant.
func (s *Service) notifyRegistered(ctx context.Context, q repository.DBTX, g domain.Game, templateID, payload, idempotency string) error {
	rows, err := q.QueryContext(ctx, `
		SELECT u.telegram_id FROM participants p JOIN users u ON u.id = p.user_id
		WHERE p.game_id=? AND p.status=?`, g.ID, domain.PartRegistered)
	if err != nil {
		return err
	}
	defer rows.Close()
	return enqueueTo(ctx, q, rows, g.ID, templateID, payload, idempotency)
}

// notifyNotReady enqueues a reminder for active participants whose gift is
// not ready (rechecked at event time).
func (s *Service) notifyNotReady(ctx context.Context, q repository.DBTX, g domain.Game, templateID, payload, idempotency string) error {
	rows, err := q.QueryContext(ctx, `
		SELECT u.telegram_id FROM participants p JOIN users u ON u.id = p.user_id
		WHERE p.game_id=? AND p.status=? AND p.gift_ready=0`, g.ID, domain.PartRegistered)
	if err != nil {
		return err
	}
	defer rows.Close()
	return enqueueTo(ctx, q, rows, g.ID, templateID, payload, idempotency)
}

func enqueueTo(ctx context.Context, d interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, rows *sql.Rows, gameID int64, templateID, payload, idempotency string) error {
	// Collect first: with a single pooled connection, enqueueing while rows
	// are open would deadlock.
	var chatIDs []int64
	for rows.Next() {
		var chatID int64
		if err := rows.Scan(&chatID); err != nil {
			return err
		}
		chatIDs = append(chatIDs, chatID)
	}
	var kb telegram.InlineKeyboard
	switch templateID {
	case "reminders.gift_deadline":
		kb = worker.KB([]telegram.Button{{Text: "Мои пожелания", Data: "btn:my_wishes"}})
	case "reminders.registration", "game.closed", "game.finished_notice", "game.cancelled_notice":
		kb = worker.KB([]telegram.Button{{Text: "Главное меню", Data: "btn:main_menu"}})
	}
	for _, chatID := range chatIDs {
		if _, err := worker.Enqueue(ctx, d, worker.Notification{
			GameID: gameID, TelegramChatID: chatID, Type: "REMINDER", TemplateID: templateID,
			Payload: []byte(payload), Idempotency: idempotency + "_" + fmt.Sprint(chatID),
			Keyboard: kb,
		}); err != nil {
			return err
		}
	}
	return nil
}

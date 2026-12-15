// Package wishlist manages optional, versioned wishlists.
package wishlist

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"

	"santa/internal/clock"
	"santa/internal/diff"
	"santa/internal/domain"
	"santa/internal/logx"
	"santa/internal/repository"
	"santa/internal/telegram"
	"santa/internal/worker"
)

// MaxLength is the wishlist size limit in Unicode code points.
const MaxLength = 2000

// Service owns wishlist revisions and giver notifications.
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

// Latest returns the current wishlist content and revision.
func (s *Service) Latest(ctx context.Context, q repository.DBTX, participantID int64) (string, bool, int64, error) {
	var content string
	var rev int64
	err := q.QueryRowContext(ctx,
		`SELECT content, revision FROM wishlist_revisions WHERE participant_id=? ORDER BY revision DESC LIMIT 1`,
		participantID).Scan(&content, &rev)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", false, 0, nil
		}
		return "", false, 0, fmt.Errorf("wishlist: latest: %w", err)
	}
	// A deleted (empty) revision means no active wishlist.
	if content == "" {
		return "", false, rev, nil
	}
	return content, true, rev, nil
}

type ownerInfo struct {
	gameID       int64
	status       domain.GameStatus
	userID       int64
	userTgID     int64
	name         string
	giftDeadline int64
}

func (s *Service) owner(ctx context.Context, q repository.DBTX, participantID int64) (ownerInfo, error) {
	row := q.QueryRowContext(ctx, `
		SELECT p.game_id, g.status, p.user_id, u.telegram_id, u.display_name, COALESCE(g.gift_deadline,0)
		FROM participants p
		JOIN games g ON g.id = p.game_id
		JOIN users u ON u.id = p.user_id
		WHERE p.id=?`, participantID)
	var o ownerInfo
	var st string
	if err := row.Scan(&o.gameID, &st, &o.userID, &o.userTgID, &o.name, &o.giftDeadline); err != nil {
		return ownerInfo{}, fmt.Errorf("wishlist: owner: %w", err)
	}
	o.status = domain.GameStatus(st)
	return o, nil
}

// Save stores a new wishlist revision (normalized). Returns the revision
// number and whether anything changed. Identical content is a no-op.
func (s *Service) Save(ctx context.Context, tx repository.DBTX, participantID int64, text string) (int64, bool, error) {
	o, err := s.owner(ctx, tx, participantID)
	if err != nil {
		return 0, false, err
	}
	switch o.status {
	case domain.StatusRegistration, domain.StatusWaiting, domain.StatusActive:
	default:
		return 0, false, fmt.Errorf("wishlist: editing is not allowed in state %s", o.status)
	}
	// Deadline enforced directly against the clock, not the scheduler
	// (spec sections 5 and 8.1): edits are allowed only before the gift
	// deadline, in every open state.
	if o.giftDeadline != 0 && s.clk.Now().UnixMilli() >= o.giftDeadline {
		return 0, false, fmt.Errorf("wishlist: the gift deadline has passed")
	}
	if len([]rune(text)) > MaxLength {
		return 0, false, fmt.Errorf("wishlist: text exceeds %d characters", MaxLength)
	}
	normalized := normalize(text)
	oldContent, hasOld, oldRev, err := s.Latest(ctx, tx, participantID)
	if err != nil {
		return 0, false, err
	}
	if hasOld && oldContent == normalized {
		s.log.Debug("wishlist.unchanged", logx.Event("wishlist.unchanged"), logx.Component("wishlist"),
			slog.Int64("actor", o.userTgID), slog.Int64("participant_id", participantID), slog.Int64("revision", oldRev))
		return oldRev, false, nil
	}
	if !hasOld && normalized == "" {
		return 0, false, nil
	}
	newRev := oldRev + 1
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO wishlist_revisions (participant_id, revision, content, created_at) VALUES (?, ?, ?, ?)`,
		participantID, newRev, normalized, s.clk.Now().UnixMilli()); err != nil {
		return 0, false, fmt.Errorf("wishlist: save: %w", err)
	}
	s.log.Info("wishlist.updated", logx.Event("wishlist.updated"), logx.Component("wishlist"),
		slog.Int64("actor", o.userTgID), slog.Int64("participant_id", participantID), slog.Int64("revision", newRev))
	if o.status == domain.StatusActive {
		if err := s.notifyGiver(ctx, tx, o, participantID, oldContent, hasOld, normalized); err != nil {
			return newRev, true, err
		}
	}
	return newRev, true, nil
}

func normalize(s string) string {
	return fmtReplace(s)
}

func fmtReplace(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				continue
			}
			out = append(out, '\n')
			continue
		}
		out = append(out, c)
	}
	return string(out)
}

// notifyGiver routes the change notification to the participant who gives a
// gift to the wishlist owner.
func (s *Service) notifyGiver(ctx context.Context, tx repository.DBTX, o ownerInfo, participantID int64, oldContent string, hasOld bool, newContent string) error {
	var assignmentID, giverTgID int64
	err := tx.QueryRowContext(ctx, `
		SELECT a.id, u.telegram_id
		FROM assignments a JOIN participants gp ON gp.id = a.giver_id JOIN users u ON u.id = gp.user_id
		WHERE a.game_id=? AND a.receiver_id=?`, o.gameID, participantID).Scan(&assignmentID, &giverTgID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil // no assignment yet (pre-draw)
		}
		return fmt.Errorf("wishlist: giver lookup: %w", err)
	}
	streamKey := fmt.Sprintf("assignment_%d", assignmentID)
	var maxSeq sql.NullInt64
	_ = tx.QueryRowContext(ctx,
		`SELECT MAX(sequence) FROM notifications WHERE stream_key=?`, streamKey).Scan(&maxSeq)
	seq := maxSeq.Int64 + 1

	var templateID string
	var payload []byte
	switch {
	case newContent == "":
		templateID = "wishlist.removed"
		payload, _ = json.Marshal(wishlistRemovedDTO{Name: o.name})
	case !hasOld || oldContent == "":
		templateID = "wishlist.added"
		payload, _ = json.Marshal(wishlistAddedDTO{Name: o.name, Wishes: newContent})
	default:
		templateID = "wishlist.changed"
		payload, _ = json.Marshal(wishlistChangedDTO{Name: o.name, Diff: diff.Lines(oldContent, newContent)})
	}
	kb := worker.KB([]telegram.Button{{Text: "Все пожелания", Data: "wish:recipient"}})
	_, err = worker.Enqueue(ctx, tx, worker.Notification{
		GameID: o.gameID, TelegramChatID: giverTgID, Type: "WISHLIST", TemplateID: templateID,
		Payload: payload, Idempotency: fmt.Sprintf("wl_%d_%d", assignmentID, seq),
		StreamKey: streamKey, Sequence: seq,
		Keyboard: kb,
	})
	if err != nil {
		return fmt.Errorf("wishlist: enqueue: %w", err)
	}
	return nil
}

// DTO payload mirrors messages DTOs (primitive fields only).
type wishlistRemovedDTO struct {
	Name string
}

type wishlistAddedDTO struct {
	Name   string
	Wishes string
}

type wishlistChangedDTO struct {
	Name string
	Diff string
}

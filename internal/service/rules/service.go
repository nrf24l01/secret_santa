// Package rules manages directional assignment allowlists (super-admin).
package rules

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"santa/internal/clock"
	"santa/internal/domain"
	"santa/internal/logx"
	"santa/internal/repository"
)

// ErrStaleRules is returned when the caller's constraint revision is stale.
var ErrStaleRules = errors.New("rules: constraint version changed, reload")

// ErrFrozen is returned when rules can no longer be edited (post-draw).
var ErrFrozen = errors.New("rules: rules are frozen after the draw")

// ErrEmptyListNeedsConfirm guards explicit empty allowlists.
var ErrEmptyListNeedsConfirm = errors.New("rules: an empty allowlist permits nobody and requires confirmation")

// DirectionRules is the current rule state for one participant.
type DirectionRules struct {
	OutgoingMode    domain.RuleMode
	IncomingMode    domain.RuleMode
	OutgoingMembers []int64 // participant IDs
	IncomingMembers []int64
	Version         int64 // game constraint_version
}

// Service owns assignment rule management.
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

// RulesFor reads the current rules of a participant.
func (s *Service) RulesFor(ctx context.Context, q repository.DBTX, participantID int64) DirectionRules {
	var out DirectionRules
	out.OutgoingMode = domain.ModeUnrestricted
	out.IncomingMode = domain.ModeUnrestricted
	rows, err := q.QueryContext(ctx, `
		SELECT participant_id, direction, mode FROM assignment_rule_modes WHERE participant_id=?`, participantID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var pid int64
			var dir, mode string
			if rows.Scan(&pid, &dir, &mode) == nil {
				if domain.RuleDirection(dir) == domain.DirectionOutgoing {
					out.OutgoingMode = domain.RuleMode(mode)
				} else {
					out.IncomingMode = domain.RuleMode(mode)
				}
			}
		}
	}
	out.OutgoingMembers = s.members(ctx, q, participantID, domain.DirectionOutgoing)
	out.IncomingMembers = s.members(ctx, q, participantID, domain.DirectionIncoming)
	_ = q.QueryRowContext(ctx, `
		SELECT g.constraint_version FROM assignment_rule_modes m
		JOIN games g ON g.id = m.game_id WHERE m.participant_id=? LIMIT 1`, participantID).Scan(&out.Version)
	// Fallback: participant without any mode row — take version from its game.
	if out.Version == 0 {
		_ = q.QueryRowContext(ctx, `
			SELECT g.constraint_version FROM participants p JOIN games g ON g.id=p.game_id WHERE p.id=?`,
			participantID).Scan(&out.Version)
	}
	return out
}

func (s *Service) members(ctx context.Context, q repository.DBTX, participantID int64, dir domain.RuleDirection) []int64 {
	rows, err := q.QueryContext(ctx, `
		SELECT allowed_participant_id FROM assignment_rule_members
		WHERE participant_id=? AND direction=? ORDER BY allowed_participant_id`, participantID, string(dir))
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// SetDirection atomically sets one direction's mode and members. revision
// must match the current game constraint_version (stale edits are rejected).
// An effective change bumps the version and writes an audit record; no-op
// saves do not. Empty allowlists require explicit confirmation by the
// caller passing allowEmpty=true.
func (s *Service) SetDirection(ctx context.Context, tx repository.DBTX, actorID int64, participantID int64, dir domain.RuleDirection, mode domain.RuleMode, members []int64, revision int64, allowEmpty bool) (int64, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT p.game_id, g.status, g.gift_deadline, g.constraint_version
		FROM participants p JOIN games g ON g.id=p.game_id WHERE p.id=?`, participantID)
	var gameID int64
	var status string
	var giftDeadline, version int64
	if err := row.Scan(&gameID, &status, &giftDeadline, &version); err != nil {
		return 0, fmt.Errorf("rules: participant: %w", err)
	}
	if domain.GameStatus(status) != domain.StatusDraft &&
		domain.GameStatus(status) != domain.StatusRegistration &&
		domain.GameStatus(status) != domain.StatusWaiting {
		return 0, ErrFrozen
	}
	if giftDeadline != 0 && s.clk.Now().UnixMilli() >= giftDeadline {
		return 0, ErrFrozen
	}
	if revision != version {
		return 0, ErrStaleRules
	}
	if mode == domain.ModeAllowlist && len(members) == 0 && !allowEmpty {
		return 0, ErrEmptyListNeedsConfirm
	}
	// Members must be distinct participants of the same game.
	for _, m := range members {
		if m == participantID {
			return 0, fmt.Errorf("rules: member must differ from owner")
		}
		var n int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM participants WHERE id=? AND game_id=?`, m, gameID).Scan(&n); err != nil || n == 0 {
			return 0, fmt.Errorf("rules: member is not a participant of the same game")
		}
	}
	current := s.RulesFor(ctx, tx, participantID)
	// No-op detection per direction.
	same := false
	switch dir {
	case domain.DirectionOutgoing:
		same = current.OutgoingMode == mode && equalMembers(current.OutgoingMembers, members)
	case domain.DirectionIncoming:
		same = current.IncomingMode == mode && equalMembers(current.IncomingMembers, members)
	}
	if same {
		return version, nil
	}
	// Replace atomically: clear old rows, write new ones.
	if _, err := tx.ExecContext(ctx, `DELETE FROM assignment_rule_members WHERE participant_id=? AND direction=?`, participantID, string(dir)); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM assignment_rule_modes WHERE participant_id=? AND direction=?`, participantID, string(dir)); err != nil {
		return 0, err
	}
	if mode == domain.ModeAllowlist {
		now := s.clk.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO assignment_rule_modes (game_id, participant_id, direction, mode, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)`, gameID, participantID, string(dir), string(mode), now, now); err != nil {
			return 0, err
		}
		for _, m := range members {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO assignment_rule_members (game_id, participant_id, direction, allowed_participant_id)
				VALUES (?, ?, ?, ?)`, gameID, participantID, string(dir), m); err != nil {
				return 0, err
			}
		}
	}
	newVersion := version + 1
	if _, err := tx.ExecContext(ctx, `UPDATE games SET constraint_version=?, updated_at=? WHERE id=?`, newVersion, s.clk.Now().UnixMilli(), gameID); err != nil {
		return 0, err
	}
	meta, _ := json.Marshal(map[string]any{
		"direction": string(dir),
		"mode":      string(mode),
		"members":   len(members),
	})
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO audit_log (actor_telegram_id, game_id, action, metadata, created_at) VALUES (?, ?, 'assignment_rules.updated', ?, ?)`,
		actorID, gameID, string(meta), s.clk.Now().UnixMilli()); err != nil {
		return 0, err
	}
	s.log.Info("assignment_rules.updated", logx.Event("assignment_rules.updated"), logx.Component("game"),
		slog.Int64("game_id", gameID), slog.Int64("actor", actorID), slog.Int64("version", newVersion), slog.Int("members", len(members)))
	return newVersion, nil
}

func equalMembers(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[int64]bool, len(a))
	for _, v := range a {
		set[v] = true
	}
	for _, v := range b {
		if !set[v] {
			return false
		}
	}
	return true
}

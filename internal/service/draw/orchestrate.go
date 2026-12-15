package draw

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"santa/internal/clock"
	"santa/internal/domain"
	"santa/internal/logx"
	"santa/internal/repository"
	"santa/internal/telegram"
	"santa/internal/worker"
)

// Fingerprint captures the state a draw confirmation was made against.
type Fingerprint struct {
	GameID            int64
	Status            string
	RosterVersion     int64
	ConstraintVersion int64
	SettingsVersion   int64
	ParticipantCount  int
}

// Outcome reports the result of a draw attempt.
type Outcome struct {
	Result      string // OK, INFEASIBLE, SEARCH_LIMIT, CANCELLED
	Assignments int
}

// ErrConfirmationStale is returned when the game changed since confirmation.
var ErrConfirmationStale = fmt.Errorf("draw: the game changed since confirmation; review and confirm again")

// ErrNoGame is returned when there is no current game.
var ErrNoGame = fmt.Errorf("draw: no current game")

// snapshot is the consistent pre-solve view.
type snapshot struct {
	game   gameRow
	roster []participantRow
	fp     Fingerprint
}

type gameRow struct {
	id                int64
	status            string
	giftDeadline      int64
	budget            string
	timezone          string
	rosterVersion     int64
	constraintVersion int64
	settingsVersion   int64
}

type participantRow struct {
	id       int64
	userID   int64
	chatID   int64
	name     string
	username string
}

// Service orchestrates the draw: snapshot → solve → atomic commit.
type Service struct {
	db     *sql.DB
	clk    clock.Clock
	rnd    Rander
	admins []int64
	log    *slog.Logger
	mu     sync.Mutex // single-flight per process (one game at a time)
}

// NewService builds the draw orchestration service.
func NewService(d *sql.DB, clk clock.Clock, rnd Rander, admins []int64, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: d, clk: clk, rnd: rnd, admins: admins, log: log}
}

// FingerprintOf computes the current confirmation fingerprint.
func (s *Service) FingerprintOf(ctx context.Context, q repository.DBTX, gameID int64) (Fingerprint, error) {
	g, err := s.loadGame(ctx, q, gameID)
	if err != nil {
		return Fingerprint{}, err
	}
	roster, err := s.loadRoster(ctx, q, gameID)
	if err != nil {
		return Fingerprint{}, err
	}
	return Fingerprint{
		GameID:            g.id,
		Status:            g.status,
		RosterVersion:     g.rosterVersion,
		ConstraintVersion: g.constraintVersion,
		SettingsVersion:   g.settingsVersion,
		ParticipantCount:  len(roster),
	}, nil
}

func (s *Service) loadGame(ctx context.Context, q repository.DBTX, gameID int64) (gameRow, error) {
	var g gameRow
	err := q.QueryRowContext(ctx, `
		SELECT id, status, COALESCE(gift_deadline,0), budget, timezone, roster_version, constraint_version, settings_version
		FROM games WHERE id=?`, gameID).Scan(&g.id, &g.status, &g.giftDeadline, &g.budget, &g.timezone,
		&g.rosterVersion, &g.constraintVersion, &g.settingsVersion)
	if err != nil {
		return gameRow{}, ErrNoGame
	}
	return g, nil
}

func (s *Service) loadRoster(ctx context.Context, q repository.DBTX, gameID int64) ([]participantRow, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT p.id, p.user_id, u.telegram_id, u.display_name, COALESCE(u.username,'')
		FROM participants p JOIN users u ON u.id=p.user_id
		WHERE p.game_id=? AND p.status=? ORDER BY p.id`, gameID, domain.PartRegistered)
	if err != nil {
		return nil, fmt.Errorf("draw: roster: %w", err)
	}
	defer rows.Close()
	var out []participantRow
	for rows.Next() {
		var p participantRow
		if err := rows.Scan(&p.id, &p.userID, &p.chatID, &p.name, &p.username); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// buildRules constructs the legal-edge graph from persisted restrictions.
func (s *Service) buildRules(ctx context.Context, q repository.DBTX, roster []participantRow) (*Rules, error) {
	n := len(roster)
	r := NewRules(n)
	idx := make(map[int64]int, n)
	for i, p := range roster {
		idx[p.id] = i
	}
	// Explicit allowlists are keyed by participant IDs; map to indices.
	type modeRow struct {
		pid       int
		dir, mode string
	}
	modes := map[int64]map[string]string{}
	rows, err := q.QueryContext(ctx, `
		SELECT m.participant_id, m.direction, m.mode
		FROM assignment_rule_modes m
		WHERE m.game_id = (SELECT game_id FROM participants WHERE id=?)`, roster[0].id)
	if err != nil {
		return nil, fmt.Errorf("draw: load rule modes: %w", err)
	}
	for rows.Next() {
		var pid int64
		var dir, mode string
		if err := rows.Scan(&pid, &dir, &mode); err != nil {
			rows.Close()
			return nil, fmt.Errorf("draw: scan rule modes: %w", err)
		}
		if modes[pid] == nil {
			modes[pid] = map[string]string{}
		}
		modes[pid][dir] = mode
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("draw: rule modes: %w", err)
	}
	members := map[int64]map[string][]int64{}
	rows2, err := q.QueryContext(ctx, `
		SELECT m.participant_id, m.direction, m.allowed_participant_id
		FROM assignment_rule_members m
		WHERE m.game_id = (SELECT game_id FROM participants WHERE id=?)`, roster[0].id)
	if err != nil {
		return nil, fmt.Errorf("draw: load rule members: %w", err)
	}
	for rows2.Next() {
		var pid, allowed int64
		var dir string
		if err := rows2.Scan(&pid, &dir, &allowed); err != nil {
			rows2.Close()
			return nil, fmt.Errorf("draw: scan rule members: %w", err)
		}
		if members[pid] == nil {
			members[pid] = map[string][]int64{}
		}
		members[pid][dir] = append(members[pid][dir], allowed)
	}
	rows2.Close()
	if err := rows2.Err(); err != nil {
		return nil, fmt.Errorf("draw: rule members: %w", err)
	}
	for i, p := range roster {
		if modes[p.id]["OUTGOING"] == "ALLOWLIST" {
			set := map[int]bool{}
			for _, m := range members[p.id]["OUTGOING"] {
				if j, ok := idx[m]; ok {
					set[j] = true
				}
			}
			r.SetOutgoing(i, set)
		}
		if modes[p.id]["INCOMING"] == "ALLOWLIST" {
			set := map[int]bool{}
			for _, m := range members[p.id]["INCOMING"] {
				if j, ok := idx[m]; ok {
					set[j] = true
				}
			}
			r.SetIncoming(i, set)
		}
	}
	return r, nil
}

// StartGame runs the full draw with snapshot revalidation and atomic commit.
func (s *Service) StartGame(ctx context.Context, q repository.DBTX, actorID int64, fp Fingerprint) (Outcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	snap, err := s.takeSnapshot(ctx, q, fp)
	if err != nil {
		return Outcome{}, err
	}
	if len(snap.roster) < 3 {
		return Outcome{}, fmt.Errorf("draw: at least 3 participants are required")
	}
	s.log.Info("game.draw.started", logx.Event("game.draw.started"), logx.Component("game"),
		slog.Int64("game_id", snap.game.id), slog.Int64("actor", actorID), slog.Int("count", len(snap.roster)))
	start := time.Now()

	// Solve outside any write transaction, bounded by the default budget.
	rules, err := s.buildRules(ctx, q, snap.roster)
	if err != nil {
		return Outcome{}, err
	}
	budget := NewExpansionsBudget()
	solver := NewSolver(ctx, rules, s.rnd, budget)
	cycle, result, err := solver.Solve(len(snap.roster))
	duration := time.Since(start)
	if err != nil {
		return Outcome{}, fmt.Errorf("draw: solver: %w", err)
	}
	s.log.Info("game.draw.completed", logx.Event("game.draw.completed"), logx.Component("game"),
		slog.Int64("game_id", snap.game.id), slog.Int64("actor", actorID), slog.Int("count", len(snap.roster)), slog.Int64("duration_ms", duration.Milliseconds()))
	if result != ResultOK {
		if rerr := s.notifySuperAdminReview(ctx, q, snap.game.id); rerr != nil {
			s.log.Warn("outbox.failed", logx.Event("outbox.failed"), logx.Component("outbox"), slog.String("error_kind", logx.SafeErr(rerr)))
		}
		return Outcome{Result: resultString(result)}, nil
	}
	assignCount, err := s.commit(ctx, q, actorID, snap, cycle, rules)
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Result: "OK", Assignments: assignCount}, nil
}

func resultString(r Result) string {
	switch r {
	case ResultInfeasible:
		return "INFEASIBLE"
	case ResultSearchLimit:
		return "SEARCH_LIMIT"
	case ResultCancelled:
		return "CANCELLED"
	}
	return "OK"
}

func (s *Service) takeSnapshot(ctx context.Context, q repository.DBTX, fp Fingerprint) (snapshot, error) {
	g, err := s.loadGame(ctx, q, fp.GameID)
	if err != nil {
		return snapshot{}, err
	}
	if g.status != fp.Status || g.rosterVersion != fp.RosterVersion ||
		g.constraintVersion != fp.ConstraintVersion || g.settingsVersion != fp.SettingsVersion {
		return snapshot{}, ErrConfirmationStale
	}
	if g.status != string(domain.StatusWaiting) && g.status != string(domain.StatusRegistration) {
		return snapshot{}, fmt.Errorf("draw: draw is only possible in WAITING or REGISTRATION")
	}
	if g.giftDeadline != 0 && s.clk.Now().UnixMilli() >= g.giftDeadline {
		return snapshot{}, fmt.Errorf("draw: the gift deadline has passed")
	}
	roster, err := s.loadRoster(ctx, q, fp.GameID)
	if err != nil {
		return snapshot{}, err
	}
	if len(roster) != fp.ParticipantCount {
		return snapshot{}, ErrConfirmationStale
	}
	return snapshot{game: g, roster: roster, fp: fp}, nil
}

// commit persists assignments atomically with full revalidation.
func (s *Service) commit(ctx context.Context, q repository.DBTX, actorID int64, snap snapshot, cycle []int, rules *Rules) (int, error) {
	// The caller owns the transaction; commit runs on it.
	tx := q

	// Recheck state and versions inside the write transaction.
	g, err := s.loadGame(ctx, tx, snap.game.id)
	if err != nil {
		return 0, err
	}
	if g.status != snap.game.status || g.rosterVersion != snap.game.rosterVersion ||
		g.constraintVersion != snap.game.constraintVersion || g.settingsVersion != snap.game.settingsVersion {
		return 0, ErrConfirmationStale
	}
	if g.giftDeadline != 0 && s.clk.Now().UnixMilli() >= g.giftDeadline {
		return 0, fmt.Errorf("draw: the gift deadline has passed")
	}
	roster, err := s.loadRoster(ctx, tx, snap.game.id)
	if err != nil {
		return 0, err
	}
	if len(roster) != len(snap.roster) {
		return 0, ErrConfirmationStale
	}
	for i := range roster {
		if roster[i].id != snap.roster[i].id {
			return 0, ErrConfirmationStale
		}
	}
	// Revalidate every candidate edge against the current constraints.
	currentRules, err := s.buildRules(ctx, tx, roster)
	if err != nil {
		return 0, err
	}
	for i := range cycle {
		from := roster[cycle[i]].id
		to := roster[cycle[(i+1)%len(cycle)]].id
		if !currentRules.EdgeAllowed(cycle[i], cycle[(i+1)%len(cycle)]) {
			return 0, fmt.Errorf("draw: edge %d→%d is no longer permitted", from, to)
		}
	}
	now := s.clk.Now().UnixMilli()
	// Read the latest wishlist revision per recipient at commit time.
	revFor := map[int64]int64{}
	wishes := map[int64]struct {
		content string
		has     bool
	}{}
	for _, p := range roster {
		var revID, revNum int64
		var content string
		err := tx.QueryRowContext(ctx, `
			SELECT id, revision, content FROM wishlist_revisions WHERE participant_id=? ORDER BY revision DESC LIMIT 1`,
			p.id).Scan(&revID, &revNum, &content)
		if err == nil {
			revFor[p.id] = revID
			wishes[p.id] = struct {
				content string
				has     bool
			}{content, true}
		} else if err != sql.ErrNoRows {
			return 0, err
		}
	}
	_ = revFor
	count := 0
	queued := 0
	hasWishes := 0
	for i := range cycle {
		giver := roster[cycle[i]]
		receiver := roster[cycle[(i+1)%len(cycle)]]
		var revID any
		if w, ok := wishes[receiver.id]; ok && w.has {
			revID = revFor[receiver.id]
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO assignments (game_id, giver_id, receiver_id, initial_wishlist_revision_id, created_at)
			VALUES (?, ?, ?, ?, ?)`, snap.game.id, giver.id, receiver.id, revID, now)
		if err != nil {
			return 0, fmt.Errorf("draw: insert assignment: %w", err)
		}
		assignmentID, _ := res.LastInsertId()
		count++
		w := wishes[receiver.id]
		if w.has {
			hasWishes++
		}
		dto := map[string]any{
			"RecipientName":     receiver.name,
			"RecipientUsername": receiver.username,
			"Wishlist":          w.content,
			"HasWishlist":       w.has,
			"GiftDeadline":      g.giftDeadline,
			"Timezone":          g.timezone,
		}
		payload, _ := json.Marshal(dto)
		kb := worker.KB(
			[]telegram.Button{{Text: "Пожелания получателя", Data: "wish:recipient"}},
			[]telegram.Button{{Text: "Написать получателю", Data: "chat:to_recipient"}},
			[]telegram.Button{{Text: "Написать Тайному Санте", Data: "chat:to_santa"}},
			[]telegram.Button{{Text: "Мои пожелания", Data: "btn:my_wishes"}},
			[]telegram.Button{{Text: "Главное меню", Data: "btn:main_menu"}},
		)
		if _, err := worker.Enqueue(ctx, tx, worker.Notification{
			GameID: snap.game.id, TelegramChatID: giver.chatID, Type: "ASSIGNMENT",
			TemplateID: "game.assignment", Payload: payload,
			Idempotency: fmt.Sprintf("assign_%d_%d", snap.game.id, giver.id),
			StreamKey:   fmt.Sprintf("assignment_%d", assignmentID), Sequence: 1,
			Keyboard: kb,
		}); err != nil {
			return 0, err
		}
		queued++
	}
	// Admin draw statistics for each admin chat.
	statsDTO, _ := json.Marshal(map[string]any{
		"Count": count, "Wishes": hasWishes, "Queued": queued,
	})
	for _, adminID := range s.admins {
		if _, err := worker.Enqueue(ctx, tx, worker.Notification{
			GameID: snap.game.id, TelegramChatID: adminID, Type: "ADMIN_STATS",
			TemplateID: "admin.draw_result", Payload: statsDTO,
			Idempotency: fmt.Sprintf("draw_stats_%d_%d", snap.game.id, adminID),
		}); err != nil {
			return 0, err
		}
	}
	// Transition to ACTIVE (closes registration implicitly) and freeze.
	if _, err := tx.ExecContext(ctx, `
		UPDATE games SET status='ACTIVE', started_at=?, updated_at=? WHERE id=?`,
		now, now, snap.game.id); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_log (actor_telegram_id, game_id, action, metadata, created_at) VALUES (?, ?, 'game.draw.completed', ?, ?)`,
		actorID, snap.game.id, fmt.Sprintf(`{"assignments":%d}`, count), now); err != nil {
		return 0, err
	}
	return count, nil
}

// notifySuperAdminReview enqueues a private review notice (no assignment data).
func (s *Service) notifySuperAdminReview(ctx context.Context, q repository.DBTX, gameID int64) error {
	for _, adminID := range s.admins {
		_, err := worker.Enqueue(ctx, q, worker.Notification{
			GameID: gameID, TelegramChatID: adminID, Type: "SUPERADMIN_REVIEW",
			TemplateID:  "superadmin.draw_blocked",
			Payload:     []byte(`{}`),
			Idempotency: fmt.Sprintf("draw_blocked_%d_%d", gameID, adminID),
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Preview validates feasibility without starting a draw; it never persists.
func (s *Service) Preview(ctx context.Context, q repository.DBTX, gameID int64) (string, string, error) {
	g, err := s.loadGame(ctx, q, gameID)
	if err != nil {
		return "", "", err
	}
	if g.status != string(domain.StatusDraft) && g.status != string(domain.StatusRegistration) && g.status != string(domain.StatusWaiting) {
		return "", "", fmt.Errorf("draw: preview is only possible before the draw")
	}
	roster, err := s.loadRoster(ctx, q, gameID)
	if err != nil {
		return "", "", err
	}
	if len(roster) < 3 {
		return "INFEASIBLE", "участников меньше трёх", nil
	}
	rules, err := s.buildRules(ctx, q, roster)
	if err != nil {
		return "", "", err
	}
	budget := NewExpansionsBudget()
	solver := NewSolver(ctx, rules, s.rnd, budget)
	cycle, result, err := solver.Solve(len(roster))
	if err != nil {
		return "", "", err
	}
	// Safe diagnostics: aggregate counts only, never candidate edges.
	noOut, noIn := 0, 0
	for i := range roster {
		if len(rules.successors(i)) == 0 {
			noOut++
		}
		if len(solver.predecessors(i)) == 0 {
			noIn++
		}
	}
	diag := strings.Join([]string{
		fmt.Sprintf("участников: %d", len(roster)),
		fmt.Sprintf("без допустимых получателей: %d", noOut),
		fmt.Sprintf("без допустимых дарителей: %d", noIn),
	}, ", ")
	_ = cycle
	switch result {
	case ResultOK:
		return "FEASIBLE", diag, nil
	case ResultInfeasible:
		return "INFEASIBLE", diag, nil
	case ResultSearchLimit:
		return "SEARCH_LIMIT", diag, nil
	default:
		return "CANCELLED", diag, nil
	}
}

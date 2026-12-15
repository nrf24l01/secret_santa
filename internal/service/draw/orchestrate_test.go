package draw

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
)

func newOrch(t *testing.T) (*Service, *db.DB, *clock.Fake) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	svc := NewService(d.DB, clk, CryptoRand{}, []int64{500}, nil)
	return svc, d, clk
}

func seedWaitingGame(t *testing.T, d *db.DB, n int, admins ...int64) (gameID int64, fp Fingerprint) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().Add(48 * time.Hour).UnixMilli()
	res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','WAITING','UTC',?, ?,1,1)`, now, now+48*3600*1000)
	if err != nil {
		t.Fatal(err)
	}
	gameID, _ = res.LastInsertId()
	for i := 0; i < n; i++ {
		if _, err := d.Exec(`INSERT INTO users (telegram_id, display_name, username, created_at, updated_at) VALUES (?, ?, ?, 1, 1)`, 1000+i, "Имя"+itoa(i), "u"+itoa(i)); err != nil {
			t.Fatal(err)
		}
		var uid int64
		if err := d.QueryRow(`SELECT id FROM users WHERE telegram_id=?`, 1000+i).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`INSERT INTO participants (game_id, user_id, status, registered_at, updated_at) VALUES (?, ?, 'REGISTERED', 1, 1)`, gameID, uid); err != nil {
			t.Fatal(err)
		}
	}
	var rv, cv, sv int64
	if err := d.QueryRow(`SELECT roster_version, constraint_version, settings_version FROM games WHERE id=?`, gameID).Scan(&rv, &cv, &sv); err != nil {
		t.Fatal(err)
	}
	_ = ctx
	return gameID, Fingerprint{GameID: gameID, Status: "WAITING", RosterVersion: rv, ConstraintVersion: cv, SettingsVersion: sv, ParticipantCount: n}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestSuccessfulDraw(t *testing.T) {
	svc, d, _ := newOrch(t)
	gameID, fp := seedWaitingGame(t, d, 4)
	// One participant has wishes.
	var pidB int64
	if err := d.QueryRow(`SELECT id FROM participants WHERE game_id=? ORDER BY id LIMIT 1 OFFSET 1`, gameID).Scan(&pidB); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO wishlist_revisions (participant_id, revision, content, created_at) VALUES (?, 1, 'Книга и чай', 1)`, pidB); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	out, err := svc.StartGame(ctx, d.DB, 1, fp)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result != "OK" || out.Assignments != 4 {
		t.Fatalf("out = %+v", out)
	}
	// Exactly one out/in edge each; single cycle; no self/reciprocal.
	type edge struct{ g, r int64 }
	var edges []edge
	rows, err := d.Query(`SELECT giver_id, receiver_id FROM assignments WHERE game_id=?`, gameID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var e edge
		if err := rows.Scan(&e.g, &e.r); err != nil {
			t.Fatal(err)
		}
		edges = append(edges, e)
	}
	giverSet := map[int64]bool{}
	receiverSet := map[int64]bool{}
	next := map[int64]int64{}
	for _, e := range edges {
		if e.g == e.r {
			t.Error("self assignment")
		}
		if giverSet[e.g] || receiverSet[e.r] {
			t.Error("duplicate giver or receiver")
		}
		giverSet[e.g] = true
		receiverSet[e.r] = true
		next[e.g] = e.r
	}
	if len(giverSet) != 4 || len(receiverSet) != 4 {
		t.Fatal("assignments incomplete")
	}
	// Single cycle check.
	seen := map[int64]bool{}
	start := edges[0].g
	cur := start
	for !seen[cur] {
		seen[cur] = true
		cur = next[cur]
	}
	if len(seen) != 4 || cur != start {
		t.Error("assignments do not form one connected cycle")
	}
	// Game is ACTIVE.
	var status string
	_ = d.QueryRow(`SELECT status FROM games WHERE id=?`, gameID).Scan(&status)
	if status != "ACTIVE" {
		t.Errorf("status = %q", status)
	}
	// Initial notifications queued (4 participants) — admin stats to 500.
	var count int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE template_id='game.assignment'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Errorf("initial notifications = %d", count)
	}
	// The initial payload contains the recipient's full wishes.
	var payload string
	if err := d.QueryRow(`SELECT payload FROM notifications WHERE template_id='game.assignment' LIMIT 1`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "Имя") {
		t.Errorf("payload missing recipient name: %s", payload)
	}
	// Stream sequence 1 per assignment.
	var badSeq int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE template_id='game.assignment' AND sequence<>1`).Scan(&badSeq); err != nil {
		t.Fatal(err)
	}
	if badSeq != 0 {
		t.Error("initial assignment must be stream sequence 1")
	}
	// Admin stats queued.
	var stats int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE type='ADMIN_STATS'`).Scan(&stats); err != nil {
		t.Fatal(err)
	}
	if stats != 1 {
		t.Errorf("admin stats = %d", stats)
	}
}

func TestConcurrentDrawCommitsOnce(t *testing.T) {
	svc, d, _ := newOrch(t)
	gameID, fp := seedWaitingGame(t, d, 4)
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	okays := 0
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := svc.StartGame(ctx, d.DB, 1, fp)
			if err == nil && out.Result == "OK" {
				mu.Lock()
				okays++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	var count int
	if err := d.QueryRow(`SELECT COUNT(*) FROM assignments WHERE game_id=?`, gameID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Errorf("assignments = %d, want 4 (committed once)", count)
	}
	if okays != 1 {
		t.Errorf("successful draw attempts = %d, want 1", okays)
	}
}

func TestStaleFingerprintRejected(t *testing.T) {
	svc, d, _ := newOrch(t)
	gameID, fp := seedWaitingGame(t, d, 4)
	// Roster changed after confirmation.
	if _, err := d.Exec(`UPDATE games SET roster_version=roster_version+1 WHERE id=?`, gameID); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := svc.StartGame(ctx, d.DB, 1, fp); err == nil {
		t.Fatal("stale confirmation must be rejected")
	}
	var count int
	_ = d.QueryRow(`SELECT COUNT(*) FROM assignments`).Scan(&count)
	if count != 0 {
		t.Error("no assignments may exist after stale rejection")
	}
	var status string
	_ = d.QueryRow(`SELECT status FROM games WHERE id=?`, gameID).Scan(&status)
	if status != "WAITING" {
		t.Errorf("status changed: %q", status)
	}
}

func TestInfeasibleDrawLeavesGameUntouched(t *testing.T) {
	svc, d, _ := newOrch(t)
	gameID, fp := seedWaitingGame(t, d, 4)
	// Impossible: participant 1 may receive only from participant 2, but
	// participant 2 may give only to participant 1 (reciprocal pair forced).
	var p1, p2 int64
	if err := d.QueryRow(`SELECT id FROM participants WHERE game_id=? ORDER BY id LIMIT 1 OFFSET 0`, gameID).Scan(&p1); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT id FROM participants WHERE game_id=? ORDER BY id LIMIT 1 OFFSET 1`, gameID).Scan(&p2); err != nil {
		t.Fatal(err)
	}
	// Impossible: p1 may only receive from p2 AND p2 may only receive
	// from p1 — a forced reciprocal pair, which a single cycle of >=3
	// participants cannot contain.
	_, _ = d.Exec(`INSERT INTO assignment_rule_modes (game_id, participant_id, direction, mode, created_at, updated_at) VALUES (?, ?, 'INCOMING', 'ALLOWLIST', 1, 1)`, gameID, p1)
	_, _ = d.Exec(`INSERT INTO assignment_rule_members (game_id, participant_id, direction, allowed_participant_id) VALUES (?, ?, 'INCOMING', ?)`, gameID, p1, p2)
	_, _ = d.Exec(`INSERT INTO assignment_rule_modes (game_id, participant_id, direction, mode, created_at, updated_at) VALUES (?, ?, 'INCOMING', 'ALLOWLIST', 1, 1)`, gameID, p2)
	_, _ = d.Exec(`INSERT INTO assignment_rule_members (game_id, participant_id, direction, allowed_participant_id) VALUES (?, ?, 'INCOMING', ?)`, gameID, p2, p1)

	ctx := context.Background()
	out, err := svc.StartGame(ctx, d.DB, 1, fp)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result != "INFEASIBLE" {
		t.Errorf("result = %q, want INFEASIBLE", out.Result)
	}
	var count int
	_ = d.QueryRow(`SELECT COUNT(*) FROM assignments`).Scan(&count)
	if count != 0 {
		t.Error("assignments must not be created on infeasible draw")
	}
	var status string
	_ = d.QueryRow(`SELECT status FROM games WHERE id=?`, gameID).Scan(&status)
	if status != "WAITING" {
		t.Errorf("registration must not close on failed draw: %q", status)
	}
	// Super-admin review notification queued.
	var review int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE type='SUPERADMIN_REVIEW'`).Scan(&review); err != nil {
		t.Fatal(err)
	}
	if review != 1 {
		t.Errorf("super-admin review notification = %d", review)
	}
}

func TestPreviewDoesNotPersist(t *testing.T) {
	svc, d, _ := newOrch(t)
	gameID, _ := seedWaitingGame(t, d, 4)
	ctx := context.Background()
	res, diag, err := svc.Preview(ctx, d.DB, gameID)
	if err != nil {
		t.Fatal(err)
	}
	if res != "FEASIBLE" {
		t.Errorf("preview = %q, want FEASIBLE", res)
	}
	if diag == "" {
		t.Error("super-admin diagnostics must be non-empty for feasible results too")
	}
	var count int
	_ = d.QueryRow(`SELECT COUNT(*) FROM assignments`).Scan(&count)
	if count != 0 {
		t.Error("preview must never persist assignments")
	}
	var status string
	_ = d.QueryRow(`SELECT status FROM games WHERE id=?`, gameID).Scan(&status)
	if status != "WAITING" {
		t.Errorf("preview changed state: %q", status)
	}
}

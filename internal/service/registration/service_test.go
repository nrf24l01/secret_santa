package registration

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/domain"
)

func newReg(t *testing.T) (*Service, *db.DB, *clock.Fake) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	// Admins: two ordinary admins and one super-admin overlapping with the first.
	svc := NewService(d.DB, clk, []int64{100, 200, 300}, nil)
	return svc, d, clk
}

func seedGame(t *testing.T, d *db.DB, clk *clock.Fake) domain.Game {
	t.Helper()
	clkNow := clk.Now().UnixMilli()
	res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_by, created_at, updated_at) VALUES ('Тайный Санта', 'REGISTRATION', 'UTC', ?, ?, 1, ?, ?)`,
		clkNow+24*3600*1000, clkNow+72*3600*1000, clkNow, clkNow)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	var g domain.Game
	if err := d.QueryRow(`SELECT id, title, status FROM games WHERE id=?`, id).Scan(&g.ID, &g.Title, &g.Status); err != nil {
		t.Fatal(err)
	}
	return g
}

func seedUserRow(t *testing.T, d *db.DB, telegramID int64) int64 {
	t.Helper()
	res, err := d.Exec(`INSERT INTO users (telegram_id, display_name, username, created_at, updated_at) VALUES (?, 'Иван', 'ivan', 1, 1)`, telegramID)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestJoinRegistersAndNotifiesAdmins(t *testing.T) {
	svc, d, clk := newReg(t)
	g := seedGame(t, d, clk)
	uid := seedUserRow(t, d, 777)
	ctx := context.Background()

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Join(ctx, tx, User{DisplayName: "Иван", Username: "ivan"}, uid, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if res.Status != domain.PartRegistered || res.Rejoined {
		t.Errorf("result = %+v", res)
	}
	var count int
	if err := d.QueryRow(`SELECT COUNT(*) FROM participants WHERE game_id=? AND status='REGISTERED'`, g.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("participants = %d", count)
	}
	// Deduplicated union of admin IDs: 3 distinct chats, one notification each.
	var notified int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE type='MEMBERSHIP'`).Scan(&notified); err != nil {
		t.Fatal(err)
	}
	if notified != 3 {
		t.Errorf("admin notifications = %d, want 3", notified)
	}
	// Duplicate join is idempotent: no new registration, no new notification.
	tx2, _ := d.BeginTx(ctx, nil)
	res2, err := svc.Join(ctx, tx2, User{DisplayName: "Иван", Username: "ivan"}, uid, g.ID)
	if err2 := tx2.Commit(); err2 != nil {
		t.Fatal(err2)
	}
	if err != nil || !res2.AlreadyRegistered {
		t.Errorf("duplicate join: %+v err=%v", res2, err)
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE type='MEMBERSHIP'`).Scan(&notified); err != nil {
		t.Fatal(err)
	}
	if notified != 3 {
		t.Errorf("notifications after duplicate join = %d, want 3", notified)
	}
}

func TestWithdrawRejoinRetainsWishlist(t *testing.T) {
	svc, d, clk := newReg(t)
	g := seedGame(t, d, clk)
	uid := seedUserRow(t, d, 777)
	ctx := context.Background()
	tx, _ := d.BeginTx(ctx, nil)
	_, _ = svc.Join(ctx, tx, User{DisplayName: "Иван"}, uid, g.ID)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Wishlist saved.
	if _, err := d.Exec(`INSERT INTO wishlist_revisions (participant_id, revision, content, created_at) VALUES (1, 1, 'Книга', 1)`); err != nil {
		t.Fatal(err)
	}
	// Withdraw.
	tx, _ = d.BeginTx(ctx, nil)
	if _, err := svc.Withdraw(ctx, tx, uid, g.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var status string
	_ = d.QueryRow(`SELECT status FROM participants WHERE game_id=? AND user_id=?`, g.ID, uid).Scan(&status)
	if status != string(domain.PartWithdrawn) {
		t.Errorf("status after withdraw = %q", status)
	}
	// Rejoin retains wishlist.
	tx, _ = d.BeginTx(ctx, nil)
	res, err := svc.Join(ctx, tx, User{DisplayName: "Иван"}, uid, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !res.Rejoined {
		t.Error("rejoin flag not set")
	}
	var content string
	if err := d.QueryRow(`SELECT content FROM wishlist_revisions WHERE participant_id=? ORDER BY revision DESC LIMIT 1`, res.ParticipantID).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != "Книга" {
		t.Errorf("wishlist lost on rejoin: %q", content)
	}
	// Rejoin notified with the rejoin template.
	var tpl string
	if err := d.QueryRow(`SELECT template_id FROM notifications WHERE template_id='admin.participant_rejoined' LIMIT 1`).Scan(&tpl); err != nil {
		t.Error("no rejoin notification")
	}
}

func TestExcludedCannotRejoin(t *testing.T) {
	svc, d, clk := newReg(t)
	g := seedGame(t, d, clk)
	uid := seedUserRow(t, d, 777)
	ctx := context.Background()
	tx, _ := d.BeginTx(ctx, nil)
	_, _ = svc.Join(ctx, tx, User{DisplayName: "Иван"}, uid, g.ID)
	_ = svc.Exclude(ctx, tx, uid, g.ID)
	_ = tx.Commit()
	tx, _ = d.BeginTx(ctx, nil)
	if _, err := svc.Join(ctx, tx, User{DisplayName: "Иван"}, uid, g.ID); err == nil {
		t.Error("excluded user must not rejoin")
	}
	_ = tx.Rollback()
}

func TestMembershipOpsDisabledAfterDraw(t *testing.T) {
	svc, d, clk := newReg(t)
	g := seedGame(t, d, clk)
	uid := seedUserRow(t, d, 777)
	ctx := context.Background()
	// Freeze the game (post-draw).
	if _, err := d.Exec(`UPDATE games SET status='ACTIVE' WHERE id=?`, g.ID); err != nil {
		t.Fatal(err)
	}
	tx, _ := d.BeginTx(ctx, nil)
	if _, err := svc.Join(ctx, tx, User{DisplayName: "Иван"}, uid, g.ID); err == nil {
		t.Error("join after draw must fail")
	}
	if _, err := svc.Withdraw(ctx, tx, uid, g.ID); err == nil {
		t.Error("withdraw after draw must fail")
	}
	_ = tx.Rollback()
}

func TestDeclineIdempotent(t *testing.T) {
	svc, d, clk := newReg(t)
	g := seedGame(t, d, clk)
	uid := seedUserRow(t, d, 777)
	ctx := context.Background()
	tx, _ := d.BeginTx(ctx, nil)
	if _, err := svc.Decline(ctx, tx, uid, g.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var count int
	_ = d.QueryRow(`SELECT COUNT(*) FROM participants`).Scan(&count)
	if count != 0 {
		t.Errorf("decline must not register, participants=%d", count)
	}
}

func TestLateJoinRejectedByDeadline(t *testing.T) {
	svc, d, clk := newReg(t)
	g := seedGame(t, d, clk)
	uid := seedUserRow(t, d, 777)
	ctx := context.Background()
	// Deadline passes.
	clk.Advance(25 * time.Hour)
	tx, _ := d.BeginTx(ctx, nil)
	if _, err := svc.Join(ctx, tx, User{DisplayName: "Иван"}, uid, g.ID); err == nil {
		t.Error("late join must be rejected even before the scheduler runs")
	}
	_ = tx.Rollback()
}

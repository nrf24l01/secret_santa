package registration

import (
	"context"
	"testing"

	"santa/internal/domain"
)

// TestRepeatedWithdrawRejoinNotifiesEachTime is the I9 regression: two
// real withdraw→rejoin cycles must produce two distinct rejoin
// notifications (transition-specific idempotency keys).
func TestRepeatedWithdrawRejoinNotifiesEachTime(t *testing.T) {
	svc, d, clk := newReg(t)
	g := seedGame(t, d, clk)
	uid := seedUserRow(t, d, 777)
	ctx := context.Background()

	// Cycle 1: join (2 notifications) + withdraw.
	tx, _ := d.BeginTx(ctx, nil)
	if _, err := svc.Join(ctx, tx, User{DisplayName: "Иван"}, uid, g.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = d.BeginTx(ctx, nil)
	if _, err := svc.Withdraw(ctx, tx, uid, g.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Cycle 2: rejoin + withdraw again.
	tx, _ = d.BeginTx(ctx, nil)
	if _, err := svc.Join(ctx, tx, User{DisplayName: "Иван"}, uid, g.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = d.BeginTx(ctx, nil)
	if _, err := svc.Withdraw(ctx, tx, uid, g.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Final rejoin.
	tx, _ = d.BeginTx(ctx, nil)
	if _, err := svc.Join(ctx, tx, User{DisplayName: "Иван"}, uid, g.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// 3 admin chats (deduped union) × (join + withdraw + rejoin + withdraw
	// + rejoin) = 3 × 5 = 15 distinct membership notifications.
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE type='MEMBERSHIP'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 15 {
		t.Errorf("membership notifications = %d, want 15 (each real transition notifies once)", n)
	}
	var rejoins int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE template_id='admin.participant_rejoined'`).Scan(&rejoins); err != nil {
		t.Fatal(err)
	}
	if rejoins != 6 {
		t.Errorf("rejoin notifications = %d, want 6 (2 rejoins × 3 admins)", rejoins)
	}
	var status string
	_ = d.QueryRow(`SELECT status FROM participants LIMIT 1`).Scan(&status)
	if status != string(domain.PartRegistered) {
		t.Errorf("final status = %q", status)
	}
}

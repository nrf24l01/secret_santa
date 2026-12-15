package game

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
)

// TestProcessDueEventsInsideOpenTransaction is the regression test for the
// scheduler deadlock: with a single pooled connection, processing due events
// inside an open transaction must not enqueue via the pool (C1).
func TestProcessDueEventsInsideOpenTransaction(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	s := NewService(d, clk, nil)
	ctx := context.Background()

	g, _ := s.CreateGame(ctx, d.DB, 1, "")
	_ = s.SetRegistrationDeadline(ctx, d.DB, g.ID, clk.Now().Add(2*time.Hour))
	_ = s.SetGiftDeadline(ctx, d.DB, g.ID, clk.Now().Add(72*time.Hour))
	_ = s.OpenRegistration(ctx, d.DB, 1)

	// A registered participant (reminders have an audience).
	if _, err := d.Exec(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (777, 'u', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	var uid int64
	if err := d.QueryRow(`SELECT id FROM users WHERE telegram_id=777`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (?, ?, 'REGISTERED', 1)`, g.ID, uid); err != nil {
		t.Fatal(err)
	}

	// Force a due registration reminder at the current schedule version.
	var ver int64
	if err := d.QueryRow(`SELECT registration_schedule_version FROM games WHERE id=?`, g.ID).Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO scheduled_events (game_id, event_type, schedule_version, scheduled_at, status) VALUES (?, 'REG_REMINDER_1H', ?, ?, 'PENDING')`,
		g.ID, ver, clk.Now().Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Run inside an open transaction, exactly like schedulerLoop.processOnce.
	// Before the fix this deadlocked on the single pooled connection.
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- s.ProcessDueEvents(ctx, tx)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		tx.Rollback()
		t.Fatal("ProcessDueEvents deadlocked inside an open transaction")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE template_id='reminders.registration'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("reminder notifications = %d, want 1", n)
	}
}

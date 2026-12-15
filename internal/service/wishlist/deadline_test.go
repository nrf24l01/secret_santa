package wishlist

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
)

// TestWishlistDeadlineEnforcedAgainstClock is the I2 regression: in an
// ACTIVE game whose gift deadline has passed, edits must be rejected even
// if the scheduler has not yet transitioned the game to FINISHED.
func TestWishlistDeadlineEnforcedAgainstClock(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	clk := clock.NewFake(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))
	svc := NewService(d.DB, clk, nil)
	ctx := context.Background()

	future := clk.Now().Add(48 * time.Hour).UnixMilli()
	res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','ACTIVE','UTC',?, ?,1,1)`, future, future)
	if err != nil {
		t.Fatal(err)
	}
	gameID, _ := res.LastInsertId()
	pid := seedParticipant(t, d, gameID, 100)

	tx, _ := d.BeginTx(ctx, nil)
	if _, _, err := svc.Save(ctx, tx, pid, "пока можно"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// The gift deadline passes; the scheduler has not run yet.
	clk.Advance(72 * time.Hour)
	tx, _ = d.BeginTx(ctx, nil)
	if _, _, err := svc.Save(ctx, tx, pid, "после дедлайна"); err == nil {
		t.Error("edit after gift deadline must be rejected against the clock")
	}
	_ = tx.Rollback()
}

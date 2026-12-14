package session

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
)

func newStore(t *testing.T) (*Store, *clock.Fake) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	clk := clock.NewFake(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	return NewStore(d.DB, clk), clk
}

func seedUser(t *testing.T, d *sql.DB, id int64) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, 'u', 1, 1)`, id); err != nil {
		t.Fatal(err)
	}
}

func seedUser2(d *db.DB, telegramID int64) int64 {
	res, err := d.Exec(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, 'u', 1, 1)`, telegramID)
	if err != nil {
		panic(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestSetGetClear(t *testing.T) {
	s, _ := newStore(t)
	seedUser(t, s.db, 1)
	if err := s.Set(t.Context(), 1, StateAwaitingWishlist, "книга", 5); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateAwaitingWishlist || got.Payload != "книга" || got.GameID != 5 {
		t.Errorf("session = %+v", got)
	}
	if err := s.Clear(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(t.Context(), 1); err != ErrNoSession {
		t.Errorf("want ErrNoSession, got %v", err)
	}
}

func TestSessionExpiry(t *testing.T) {
	s, clk := newStore(t)
	seedUser(t, s.db, 1)
	_ = s.Set(t.Context(), 1, StateAwaitingWishlist, "x", 5)
	clk.Advance(31 * time.Minute)
	if _, err := s.Get(t.Context(), 1); err != ErrNoSession {
		t.Errorf("expired session must vanish, got %v", err)
	}
}

func TestSessionGameScoped(t *testing.T) {
	s, _ := newStore(t)
	seedUser(t, s.db, 1)
	_ = s.Set(t.Context(), 1, StateAwaitingWishlist, "x", 5)
	if _, err := s.GetScoped(t.Context(), 1, 9); err != ErrNoSession {
		t.Errorf("cross-game session must be rejected, got %v", err)
	}
	got, err := s.GetScoped(t.Context(), 1, 5)
	if err != nil {
		t.Fatal(err)
	}
	if got.GameID != 5 {
		t.Errorf("game = %d", got.GameID)
	}
}

func TestSessionPersistsAcrossReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "t.db")
	d, err := db.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(time.Now())
	s := NewStore(d.DB, clk)
	uid := seedUser2(d, 7)
	if err := s.Set(t.Context(), uid, StateAdminAwaitingBroadcast, "текст", 3); err != nil {
		t.Fatal(err)
	}
	d.Close()

	d2, err := db.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	s2 := NewStore(d2.DB, clk)
	got, err := s2.Get(t.Context(), uid)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateAdminAwaitingBroadcast || got.Payload != "текст" {
		t.Errorf("session lost across restart: %+v", got)
	}
}

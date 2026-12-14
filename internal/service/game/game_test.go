package game

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/domain"
)

func newService(t *testing.T) (*Service, *clock.Fake, *db.DB) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	return NewService(d, clk, nil), clk, d
}

func TestCreateGameAndSingleNonTerminal(t *testing.T) {
	s, _, d := newService(t)
	ctx := context.Background()
	g, err := s.CreateGame(ctx, d.DB, 111, "")
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != domain.StatusDraft {
		t.Errorf("status = %q", g.Status)
	}
	if g.Title != "Тайный Санта" {
		t.Errorf("default title = %q", g.Title)
	}
	if _, err = s.CreateGame(ctx, d.DB, 222, ""); err == nil {
		t.Error("second non-terminal game must be rejected")
	}
	// Cancel, then create again.
	if err = s.Cancel(ctx, d.DB, 111); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateGame(ctx, d.DB, 222, "Новая игра"); err != nil {
		t.Errorf("game after cancel: %v", err)
	}
}

func TestDeadlineParsing(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	cases := []struct {
		in   string
		tz   string
		want time.Time
		fail bool
	}{
		{"30m", "UTC", clk.Now().Add(30 * time.Minute), false},
		{"12h", "UTC", clk.Now().Add(12 * time.Hour), false},
		{"3d", "UTC", clk.Now().Add(72 * time.Hour), false},
		{"7d", "UTC", clk.Now().Add(168 * time.Hour), false},
		{"20.12.2026 18:00", "Europe/Moscow", time.Date(2026, 12, 20, 18, 0, 0, 0, mustLoc("Europe/Moscow")), false},
		{"garbage", "UTC", time.Time{}, true},
		{"29.03.2026 02:30", "Europe/Berlin", time.Time{}, true}, // nonexistent (DST gap)
		{"32.12.2026 18:00", "UTC", time.Time{}, true},           // invalid day
	}
	for _, c := range cases {
		got, err := ParseDeadlineInput(c.in, c.tz, clk.Now())
		if c.fail {
			if err == nil {
				t.Errorf("ParseDeadlineInput(%q) should fail", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseDeadlineInput(%q): %v", c.in, err)
			continue
		}
		if !got.Equal(c.want) {
			t.Errorf("ParseDeadlineInput(%q) = %v, want %v", c.in, got.UTC(), c.want.UTC())
		}
	}
}

func mustLoc(name string) *time.Location {
	l, _ := time.LoadLocation(name)
	return l
}

func TestOpenRegistrationValidation(t *testing.T) {
	s, clk, d := newService(t)
	ctx := context.Background()
	g, _ := s.CreateGame(ctx, d.DB, 111, "")

	// Missing deadlines.
	if err := s.OpenRegistration(ctx, d.DB, 111); err == nil {
		t.Error("opening without deadlines must fail")
	}
	// Registration deadline in the past relative to gift deadline.
	reg := clk.Now().Add(24 * time.Hour)
	gift := clk.Now().Add(2 * time.Hour)
	if err := s.SetDeadlines(ctx, d.DB, g.ID, reg, gift); err == nil {
		t.Error("gift deadline must be strictly later than registration")
	}
	gift = clk.Now().Add(72 * time.Hour)
	if err := s.SetDeadlines(ctx, d.DB, g.ID, reg, gift); err != nil {
		t.Fatal(err)
	}
	if err := s.OpenRegistration(ctx, d.DB, 111); err != nil {
		t.Fatal(err)
	}
	g, _ = s.CurrentGame(ctx, d.DB)
	if g.Status != domain.StatusRegistration {
		t.Errorf("status = %q", g.Status)
	}
	// Close → WAITING; reopen requires a future deadline.
	if err := s.CloseRegistration(ctx, d.DB, 111); err != nil {
		t.Fatal(err)
	}
	g, _ = s.CurrentGame(ctx, d.DB)
	if g.Status != domain.StatusWaiting {
		t.Errorf("after close: %q", g.Status)
	}
	if err := s.OpenRegistration(ctx, d.DB, 111); err != nil {
		t.Fatal(err)
	}
	// Deadline passed since opening: reject late registration via clock.
	clk.Advance(25 * time.Hour)
	if err := s.JoinCheck(ctx, d.DB); err == nil {
		t.Error("registration must be rejected after deadline regardless of state")
	}
}

func TestGiftDeadlineEditableAfterDraw(t *testing.T) {
	s, clk, d := newService(t)
	ctx := context.Background()
	g, _ := s.CreateGame(ctx, d.DB, 111, "")
	reg := clk.Now().Add(24 * time.Hour)
	gift := clk.Now().Add(72 * time.Hour)
	_ = s.SetDeadlines(ctx, d.DB, g.ID, reg, gift)
	_ = s.OpenRegistration(ctx, d.DB, 111)
	_ = s.CloseRegistration(ctx, d.DB, 111)
	// Simulate draw by direct transition through service.
	if err := s.MarkDrawn(ctx, d.DB); err != nil {
		t.Fatal(err)
	}
	// Past gift deadline rejected after draw.
	if err := s.SetGiftDeadline(ctx, d.DB, g.ID, clk.Now().Add(-time.Hour)); err == nil {
		t.Error("past gift deadline after draw must be rejected")
	}
	if err := s.SetGiftDeadline(ctx, d.DB, g.ID, clk.Now().Add(48*time.Hour)); err != nil {
		t.Errorf("future gift deadline after draw: %v", err)
	}
}

func TestScheduleCreationSkipsElapsedThresholds(t *testing.T) {
	s, clk, d := newService(t)
	ctx := context.Background()
	g, _ := s.CreateGame(ctx, d.DB, 111, "")
	_ = g
	// Deadline 2 hours away: only the 1h reminder fits.
	_ = s.SetRegistrationDeadline(ctx, d.DB, g.ID, clk.Now().Add(2*time.Hour))
	_ = s.SetGiftDeadline(ctx, d.DB, g.ID, clk.Now().Add(72*time.Hour))
	_ = s.OpenRegistration(ctx, d.DB, 111)
	var count int
	if err := d.QueryRow(`SELECT COUNT(*) FROM scheduled_events WHERE event_type IN ('REG_REMINDER_24H','REG_REMINDER_1H') AND status='PENDING'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("reg reminders pending = %d, want 1", count)
	}
	var giftCount int
	if err := d.QueryRow(`SELECT COUNT(*) FROM scheduled_events WHERE event_type LIKE 'GIFT_%' AND status='PENDING'`).Scan(&giftCount); err != nil {
		t.Fatal(err)
	}
	if giftCount != 3 {
		t.Errorf("gift events pending = %d, want 3", giftCount)
	}
	// Changing the registration deadline bumps the version and cancels old events.
	_ = s.SetRegistrationDeadline(ctx, d.DB, g.ID, clk.Now().Add(48*time.Hour))
	var cancelled int
	var ver int
	if err := d.QueryRow(`SELECT COUNT(*) FROM scheduled_events WHERE event_type LIKE 'REG_%' AND status='CANCELLED'`).Scan(&cancelled); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT registration_schedule_version FROM games WHERE id=?`, g.ID).Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if cancelled == 0 || ver < 2 {
		t.Errorf("cancelled=%d version=%d", cancelled, ver)
	}
}

func TestSchedulerAutoClosesAndCancels(t *testing.T) {
	s, clk, d := newService(t)
	ctx := context.Background()
	g, _ := s.CreateGame(ctx, d.DB, 111, "")
	_ = d
	_ = s.SetRegistrationDeadline(ctx, d.DB, g.ID, clk.Now().Add(2*time.Hour))
	_ = s.SetGiftDeadline(ctx, d.DB, g.ID, clk.Now().Add(72*time.Hour))
	_ = s.OpenRegistration(ctx, d.DB, 111)

	// Registration deadline passes: REG_CLOSED event fires → WAITING.
	clk.Advance(3 * time.Hour)
	if err := s.ProcessDueEvents(ctx, d.DB); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(ctx, d.DB, g.ID)
	if got.Status != domain.StatusWaiting {
		t.Errorf("status after reg deadline = %q, want WAITING", got.Status)
	}

	// Gift deadline passes without a draw → CANCELLED.
	clk.Advance(70 * time.Hour)
	if err := s.ProcessDueEvents(ctx, d.DB); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Get(ctx, d.DB, g.ID)
	if got.Status != domain.StatusCancelled {
		t.Errorf("status after gift deadline = %q, want CANCELLED", got.Status)
	}
}

func TestSchedulerAutoFinishesActive(t *testing.T) {
	s, clk, d := newService(t)
	ctx := context.Background()
	g, _ := s.CreateGame(ctx, d.DB, 111, "")
	_ = s.SetRegistrationDeadline(ctx, d.DB, g.ID, clk.Now().Add(2*time.Hour))
	_ = s.SetGiftDeadline(ctx, d.DB, g.ID, clk.Now().Add(72*time.Hour))
	_ = s.OpenRegistration(ctx, d.DB, 111)
	_ = s.CloseRegistration(ctx, d.DB, 111)
	if err := s.MarkDrawn(ctx, d.DB); err != nil {
		t.Fatal(err)
	}
	clk.Advance(73 * time.Hour)
	if err := s.ProcessDueEvents(ctx, d.DB); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(ctx, d.DB, g.ID)
	if got.Status != domain.StatusFinished {
		t.Errorf("status = %q, want FINISHED", got.Status)
	}
}

func TestDeadlineChangeDoesNotDuplicateReminders(t *testing.T) {
	s, clk, d := newService(t)
	ctx := context.Background()
	g, _ := s.CreateGame(ctx, d.DB, 111, "")
	_ = s.SetRegistrationDeadline(ctx, d.DB, g.ID, clk.Now().Add(48*time.Hour))
	_ = s.SetGiftDeadline(ctx, d.DB, g.ID, clk.Now().Add(72*time.Hour))
	_ = s.OpenRegistration(ctx, d.DB, 111)
	// Change gift deadline twice more.
	_ = s.SetGiftDeadline(ctx, d.DB, g.ID, clk.Now().Add(96*time.Hour))
	_ = s.SetGiftDeadline(ctx, d.DB, g.ID, clk.Now().Add(120*time.Hour))
	var pending int
	if err := d.QueryRow(`SELECT COUNT(*) FROM scheduled_events WHERE event_type='GIFT_REMINDER_24H' AND status='PENDING'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Errorf("pending GIFT_REMINDER_24H = %d, want 1", pending)
	}
}

func TestFinishAndCancelValidation(t *testing.T) {
	s, clk, d := newService(t)
	ctx := context.Background()
	g, _ := s.CreateGame(ctx, d.DB, 111, "")
	// Cancel only for non-terminal states — fine here.
	if err := s.Cancel(ctx, d.DB, g.ID); err != nil {
		t.Fatal(err)
	}
	// Finishing a CANCELLED game must fail.
	if err := s.Finish(ctx, d.DB, g.ID); err == nil {
		t.Error("finish of cancelled game must fail")
	}
	clk.Advance(time.Hour)
	// A new game is possible after cancellation.
	if _, err := s.CreateGame(ctx, d.DB, 112, ""); err != nil {
		t.Errorf("new game after cancel: %v", err)
	}
}

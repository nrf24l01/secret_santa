package gift

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/domain"
	"santa/internal/service/game"
	"santa/internal/worker"
)

func newGift(t *testing.T) (*Service, *db.DB, *clock.Fake) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	clk := clock.NewFake(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	return NewService(d.DB, clk, nil), d, clk
}

func seedActive(t *testing.T, d *db.DB, n int) int64 {
	t.Helper()
	future := time.Now().Add(720 * time.Hour).UnixMilli()
	res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','ACTIVE','UTC',?, ?,1,1)`, future, future)
	if err != nil {
		t.Fatal(err)
	}
	gameID, _ := res.LastInsertId()
	for i := 0; i < n; i++ {
		var uid int64
		if err := d.QueryRow(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, 'n', 1, 1) RETURNING id`, 3000+i).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (?, ?, 'REGISTERED', 1)`, gameID, uid); err != nil {
			t.Fatal(err)
		}
	}
	return gameID
}

func TestToggleReady(t *testing.T) {
	svc, d, _ := newGift(t)
	gameID := seedActive(t, d, 3)
	var pid int64
	if err := d.QueryRow(`SELECT id FROM participants WHERE game_id=? LIMIT 1`, gameID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tx, _ := d.BeginTx(ctx, nil)
	if err := svc.SetReady(ctx, tx, pid, true); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	var ready int
	var readyAt int64
	if err := d.QueryRow(`SELECT gift_ready, COALESCE(gift_ready_at,0) FROM participants WHERE id=?`, pid).Scan(&ready, &readyAt); err != nil {
		t.Fatal(err)
	}
	if ready != 1 || readyAt == 0 {
		t.Errorf("ready=%d at=%d", ready, readyAt)
	}
	// Toggle off.
	tx, _ = d.BeginTx(ctx, nil)
	if err := svc.SetReady(ctx, tx, pid, false); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	if err := d.QueryRow(`SELECT gift_ready FROM participants WHERE id=?`, pid).Scan(&ready); err != nil {
		t.Fatal(err)
	}
	if ready != 0 {
		t.Error("toggle off failed")
	}
}

func TestToggleReadyOnlyInActiveBeforeDeadline(t *testing.T) {
	svc, d, clk := newGift(t)
	ctx := context.Background()
	// Registration state.
	future := time.Now().Add(720 * time.Hour).UnixMilli()
	res, _ := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','REGISTRATION','UTC',?, ?,1,1)`, future, future)
	gameID, _ := res.LastInsertId()
	var uid int64
	if err := d.QueryRow(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (3000, 'n', 1, 1) RETURNING id`, 3000).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	res2, _ := d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (?, ?, 'REGISTERED', 1)`, gameID, uid)
	pid, _ := res2.LastInsertId()
	tx, _ := d.BeginTx(ctx, nil)
	if err := svc.SetReady(ctx, tx, pid, true); err == nil {
		t.Error("readiness before draw must be rejected")
	}
	_ = tx.Rollback()

	// ACTIVE but deadline passed.
	res3, _ := d.Exec(`UPDATE games SET status='ACTIVE', gift_deadline=? WHERE id=?`, clk.Now().Add(-time.Hour).UnixMilli(), gameID)
	_ = res3
	tx, _ = d.BeginTx(ctx, nil)
	if err := svc.SetReady(ctx, tx, pid, true); err == nil {
		t.Error("readiness after gift deadline must be rejected")
	}
	_ = tx.Rollback()
}

func TestStatsAggregates(t *testing.T) {
	svc, d, _ := newGift(t)
	gameID := seedActive(t, d, 4)
	if _, err := d.Exec(`UPDATE participants SET gift_ready=1 WHERE id IN (SELECT id FROM participants WHERE game_id=? LIMIT 2)`, gameID); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := svc.Stats(ctx, d, gameID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Participants != 4 || st.Ready != 2 {
		t.Errorf("stats = %+v", st)
	}
}

func TestCancelStopsPendingDeliveries(t *testing.T) {
	svc, d, _ := newGift(t)
	gameID := seedActive(t, d, 3)
	ctx := context.Background()
	var chatID int64
	if err := d.QueryRow(`SELECT telegram_id FROM users LIMIT 1`).Scan(&chatID); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Enqueue(ctx, d.DB, worker.Notification{
		GameID: gameID, TelegramChatID: chatID, Type: "CHAT", TemplateID: "chat.incoming_from_santa",
		Payload: []byte(`{}`), Idempotency: "m1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO chat_messages (assignment_id, sender_participant_id, recipient_participant_id, content, created_at, delivery_state)
		SELECT 0,0,0,'x',1,'PENDING' WHERE (SELECT COUNT(*) FROM assignments)=0`); err != nil {
		// No assignments in this fixture; skip chat message test part.
		_ = err
	}
	if err := svc.CancelGame(ctx, d.DB, 0, gameID); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := d.QueryRow(`SELECT status FROM games WHERE id=?`, gameID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(domain.StatusCancelled) {
		t.Errorf("status = %q", status)
	}
	var pending int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE game_id=? AND status IN ('PENDING','PROCESSING')`, gameID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Errorf("pending notifications after cancel = %d", pending)
	}
	var cancelled int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE game_id=? AND status='CANCELLED'`, gameID).Scan(&cancelled); err != nil {
		t.Fatal(err)
	}
	if cancelled != 1 {
		t.Errorf("cancelled notifications = %d", cancelled)
	}
}

func TestReminderSkipsReadyParticipants(t *testing.T) {
	_, d, clk := newGift(t)
	gameID := seedActive(t, d, 3)
	ctx := context.Background()
	// First participant ready.
	var first int64
	if err := d.QueryRow(`SELECT id FROM participants WHERE game_id=? ORDER BY id LIMIT 1`, gameID).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE participants SET gift_ready=1, gift_ready_at=1 WHERE id=?`, first); err != nil {
		t.Fatal(err)
	}
	// A due gift reminder for the current schedule version.
	var ver int64
	if err := d.QueryRow(`SELECT gift_schedule_version FROM games WHERE id=?`, gameID).Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO scheduled_events (game_id, event_type, schedule_version, scheduled_at, status) VALUES (?, 'GIFT_REMINDER_24H', ?, ?, 'PENDING')`,
		gameID, ver, clk.Now().Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	gs := game.NewService(d, clk, nil)
	if err := gs.ProcessDueEvents(ctx, d.DB); err != nil {
		t.Fatal(err)
	}
	var notified int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE template_id='reminders.gift_deadline'`).Scan(&notified); err != nil {
		t.Fatal(err)
	}
	if notified != 2 {
		t.Errorf("gift reminder notifications = %d, want 2 (ready participant skipped)", notified)
	}
	// And the ready participant is not among them.
	var readyNotified int
	if err := d.QueryRow(`
		SELECT COUNT(*) FROM notifications n
		JOIN users u ON u.telegram_id = n.telegram_chat_id
		JOIN participants p ON p.user_id = u.id
		WHERE n.template_id='reminders.gift_deadline' AND p.id=?`, first).Scan(&readyNotified); err != nil {
		t.Fatal(err)
	}
	if readyNotified != 0 {
		t.Error("ready participant was reminded")
	}
}

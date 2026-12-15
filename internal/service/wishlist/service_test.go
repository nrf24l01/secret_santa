package wishlist

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/worker"
)

func newSvc(t *testing.T) (*Service, *db.DB, *clock.Fake) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	return NewService(d.DB, clk, nil), d, clk
}

func seedDrawnGame(t *testing.T, d *db.DB) int64 {
	t.Helper()
	res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','ACTIVE','UTC',?, ?,1,1)`, time.Now().Add(48*time.Hour).UnixMilli(), time.Now().Add(720*time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func seedParticipant(t *testing.T, d *db.DB, gameID, telegramID int64) int64 {
	t.Helper()
	var uid int64
	if err := d.QueryRow(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, 'n', 1, 1) RETURNING id`, telegramID).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	res, err := d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (?, ?, 'REGISTERED', 1)`, gameID, uid)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := res.LastInsertId()
	return pid
}

func TestSaveCreatesRevisionsAndNoOps(t *testing.T) {
	svc, d, _ := newSvc(t)
	ctx := context.Background()
	gameID := seedDrawnGame(t, d)
	pid := seedParticipant(t, d, gameID, 100)

	tx, _ := d.BeginTx(ctx, nil)
	rev, changed, err := svc.Save(ctx, tx, pid, "Книга\r\nЧёрный чай.\n")
	if err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	if !changed || rev != 1 {
		t.Errorf("rev=%d changed=%v", rev, changed)
	}
	content, has, _, _ := svc.Latest(ctx, d, pid)
	if !has || content != "Книга\nЧёрный чай.\n" {
		t.Errorf("normalized content = %q", content)
	}
	// Identical save is a no-op.
	tx, _ = d.BeginTx(ctx, nil)
	rev2, changed2, _ := svc.Save(ctx, tx, pid, "Книга\nЧёрный чай.\n")
	_ = tx.Commit()
	if changed2 || rev2 != rev {
		t.Errorf("identical save: rev=%d changed=%v", rev2, changed2)
	}
	// Deletion creates an empty revision.
	tx, _ = d.BeginTx(ctx, nil)
	rev3, changed3, _ := svc.Save(ctx, tx, pid, "")
	_ = tx.Commit()
	if !changed3 || rev3 != 2 {
		t.Errorf("delete: rev=%d changed=%v", rev3, changed3)
	}
	content, has, _, _ = svc.Latest(ctx, d, pid)
	if has || content != "" {
		t.Errorf("after delete: %q %v", content, has)
	}
	// Deleting an already empty wishlist is a no-op.
	tx, _ = d.BeginTx(ctx, nil)
	_, changed4, _ := svc.Save(ctx, tx, pid, "")
	_ = tx.Commit()
	if changed4 {
		t.Error("second delete must be a no-op")
	}
}

func TestSaveEnforcesLength(t *testing.T) {
	svc, d, _ := newSvc(t)
	ctx := context.Background()
	gameID := seedDrawnGame(t, d)
	pid := seedParticipant(t, d, gameID, 100)
	tx, _ := d.BeginTx(ctx, nil)
	_, _, err := svc.Save(ctx, tx, pid, strings.Repeat("б", 2001))
	if err == nil {
		t.Error("over-limit wishlist must be rejected")
	}
	_ = tx.Rollback()
	tx, _ = d.BeginTx(ctx, nil)
	if _, _, err := svc.Save(ctx, tx, pid, strings.Repeat("б", 2000)); err != nil {
		t.Errorf("2000 code points must pass: %v", err)
	}
	_ = tx.Commit()
}

func TestConcurrentSavesSerialize(t *testing.T) {
	svc, d, _ := newSvc(t)
	ctx := context.Background()
	gameID := seedDrawnGame(t, d)
	pid := seedParticipant(t, d, gameID, 100)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			tx, err := d.BeginTx(ctx, nil)
			if err != nil {
				t.Error(err)
				return
			}
			if _, _, err := svc.Save(ctx, tx, pid, "текст "+strings.Repeat("x", n+1)); err != nil {
				t.Error(err)
			}
			if err := tx.Commit(); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	var maxRev int
	if err := d.QueryRow(`SELECT MAX(revision) FROM wishlist_revisions WHERE participant_id=?`, pid).Scan(&maxRev); err != nil {
		t.Fatal(err)
	}
	if maxRev != 2 {
		t.Errorf("max revision = %d, want 2 (distinct, no lost update)", maxRev)
	}
}

func TestChangeNotifiesGiverNotReceiver(t *testing.T) {
	svc, d, _ := newSvc(t)
	ctx := context.Background()
	gameID := seedDrawnGame(t, d)
	// A(1) -> B(2) -> C(3) -> A: B's giver is A, B gives to C.
	a := seedParticipant(t, d, gameID, 100)
	b := seedParticipant(t, d, gameID, 200)
	c := seedParticipant(t, d, gameID, 300)
	if _, err := d.Exec(`INSERT INTO assignments (game_id, giver_id, receiver_id, created_at) VALUES (?,?,?,1)`, gameID, a, b); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO assignments (game_id, giver_id, receiver_id, created_at) VALUES (?,?,?,1)`, gameID, b, c); err != nil {
		t.Fatal(err)
	}
	// Initial assignment notification (stream seq 1) for A's assignment.
	chatA, _ := telegramChat(t, d, a)
	if _, err := worker.Enqueue(ctx, d.DB, worker.Notification{
		GameID: gameID, TelegramChatID: chatA, Type: "ASSIGNMENT", TemplateID: "game.assignment",
		Payload: []byte(`{}`), Idempotency: "init_1", StreamKey: streamKeyFor(d, t, gameID, a), Sequence: 1,
	}); err != nil {
		t.Fatal(err)
	}
	// B changes wishes → A must be notified, C must not.
	tx, _ := d.BeginTx(ctx, nil)
	if _, _, err := svc.Save(ctx, tx, b, "Новые пожелания"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var notifiedTo int64
	var seq int64
	var tpl string
	if err := d.QueryRow(`SELECT n.telegram_chat_id, n.sequence, n.template_id FROM notifications n WHERE n.type='WISHLIST'`).Scan(&notifiedTo, &seq, &tpl); err != nil {
		t.Fatal("no wishlist notification:", err)
	}
	if notifiedTo != chatA {
		t.Errorf("wishlist notification went to chat %d, want giver chat %d", notifiedTo, chatA)
	}
	if seq != 2 {
		t.Errorf("sequence = %d, want 2 (after initial assignment)", seq)
	}
	if tpl != "wishlist.added" {
		t.Errorf("template = %q (new wishes on empty → added)", tpl)
	}
}

func TestPreDrawSaveDoesNotNotify(t *testing.T) {
	svc, d, _ := newSvc(t)
	ctx := context.Background()
	res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','REGISTRATION','UTC',?, ?,1,1)`, time.Now().Add(48*time.Hour).UnixMilli(), time.Now().Add(720*time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	gameID, _ := res.LastInsertId()
	pid := seedParticipant(t, d, gameID, 100)
	tx, _ := d.BeginTx(ctx, nil)
	if _, _, err := svc.Save(ctx, tx, pid, "Книга"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = d.QueryRow(`SELECT COUNT(*) FROM notifications`).Scan(&n)
	if n != 0 {
		t.Errorf("pre-draw save must not notify, notifications=%d", n)
	}
}

func TestEditsRejectedAfterGameEnds(t *testing.T) {
	svc, d, _ := newSvc(t)
	ctx := context.Background()
	res, _ := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','FINISHED','UTC',1,2,1,1)`)
	gameID, _ := res.LastInsertId()
	pid := seedParticipant(t, d, gameID, 100)
	tx, _ := d.BeginTx(ctx, nil)
	if _, _, err := svc.Save(ctx, tx, pid, "Книга"); err == nil {
		t.Error("edits after game end must be rejected")
	}
	_ = tx.Rollback()
}

func telegramChat(t *testing.T, d *db.DB, participantID int64) (int64, int64) {
	t.Helper()
	var chatID int64
	if err := d.QueryRow(`SELECT u.telegram_id FROM participants p JOIN users u ON u.id=p.user_id WHERE p.id=?`, participantID).Scan(&chatID); err != nil {
		t.Fatal(err)
	}
	return chatID, participantID
}

func streamKeyFor(d *db.DB, t *testing.T, gameID, participantID int64) string {
	t.Helper()
	var sk string
	if err := d.QueryRow(`SELECT 'assignment_' || id FROM assignments WHERE game_id=? AND giver_id=?`, gameID, participantID).Scan(&sk); err != nil {
		t.Fatal(err)
	}
	return sk
}

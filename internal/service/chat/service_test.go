package chat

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

func newChat(t *testing.T) (*Service, *db.DB) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	clk := clock.NewFake(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	return NewService(d.DB, clk, nil), d
}

// seedCycle sets up ACTIVE game with A→B→C→A and returns participant IDs.
func seedCycle(t *testing.T, d *db.DB) (a, b, c int64) {
	t.Helper()
	future := time.Now().Add(720 * time.Hour).UnixMilli()
	res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','ACTIVE','UTC',?, ?,1,1)`, future, future)
	if err != nil {
		t.Fatal(err)
	}
	gameID, _ := res.LastInsertId()
	var pids []int64
	for i := int64(0); i < 3; i++ {
		var uid int64
		if err := d.QueryRow(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, ?, 1, 1) RETURNING id`, 2000+i, "Имя"+string(rune('А'+i))).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		res, err := d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (?, ?, 'REGISTERED', 1)`, gameID, uid)
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := res.LastInsertId()
		pids = append(pids, pid)
	}
	// Cycle: p0 → p1 → p2 → p0.
	for i := 0; i < 3; i++ {
		if _, err := d.Exec(`INSERT INTO assignments (game_id, giver_id, receiver_id, created_at) VALUES (?,?,?,1)`, gameID, pids[i], pids[(i+1)%3]); err != nil {
			t.Fatal(err)
		}
	}
	return pids[0], pids[1], pids[2]
}

func TestSendToRecipientAndReply(t *testing.T) {
	svc, d := newChat(t)
	a, b, _ := seedCycle(t, d)
	ctx := context.Background()
	// A writes to recipient B.
	tx, _ := d.BeginTx(ctx, nil)
	msgID, _, err := svc.Send(ctx, tx, a, "Какой размер футболки ты носишь?", TargetRecipient, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if msgID == 0 {
		t.Fatal("no message id")
	}
	// B receives from their Santa (A) with name-only DTO.
	var tpl, payload string
	var chatID int64
	if err := d.QueryRow(`SELECT template_id, payload, telegram_chat_id FROM notifications WHERE type='CHAT'`).Scan(&tpl, &payload, &chatID); err != nil {
		t.Fatal("no chat notification:", err)
	}
	if tpl != "chat.incoming_from_santa" {
		t.Errorf("template = %q", tpl)
	}
	// from_santa payload carries text only — no giver identity (section 9.2).
	if !strings.Contains(payload, "Какой размер") {
		t.Errorf("payload missing text: %s", payload)
	}
	if strings.Contains(payload, "ИмяА") || strings.Contains(payload, "2000") || strings.Contains(payload, "@") {
		t.Errorf("payload leaks giver identity: %s", payload)
	}
	// B replies to that message.
	if err := svc.MarkDelivered(ctx, d, msgID, true); err != nil {
		t.Fatal(err)
	}
	tx, _ = d.BeginTx(ctx, nil)
	if _, _, err := svc.Send(ctx, tx, b, "Обычно ношу L.", TargetSanta, "", 0, &msgID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var tpl2 string
	if err := d.QueryRow(`SELECT template_id FROM notifications WHERE type='CHAT' AND template_id<>'chat.incoming_from_santa'`).Scan(&tpl2); err != nil {
		t.Fatal("no reply notification:", err)
	}
	if tpl2 != "chat.incoming_from_recipient" {
		t.Errorf("reply template = %q", tpl2)
	}
}

func TestBWritesCNotA(t *testing.T) {
	svc, d := newChat(t)
	_, b, c := seedCycle(t, d)
	ctx := context.Background()
	tx, _ := d.BeginTx(ctx, nil)
	if _, _, err := svc.Send(ctx, tx, b, "Привет", TargetRecipient, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	// The notification must go to C (B's recipient), not A.
	var chatID int64
	if err := d.QueryRow(`SELECT telegram_chat_id FROM notifications WHERE type='CHAT'`).Scan(&chatID); err != nil {
		t.Fatal(err)
	}
	var cChat int64
	if err := d.QueryRow(`SELECT u.telegram_id FROM participants p JOIN users u ON u.id=p.user_id WHERE p.id=?`, c).Scan(&cChat); err != nil {
		t.Fatal(err)
	}
	if chatID != cChat {
		t.Errorf("notification went to %d, want %d", chatID, cChat)
	}
}

func TestRateLimit(t *testing.T) {
	svc, d := newChat(t)
	a, _, _ := seedCycle(t, d)
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		tx, _ := d.BeginTx(ctx, nil)
		if _, _, err := svc.Send(ctx, tx, a, "сообщение", TargetRecipient, "", 0, nil); err != nil {
			t.Fatalf("message %d rejected: %v", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	tx, _ := d.BeginTx(ctx, nil)
	if _, _, err := svc.Send(ctx, tx, a, "одиннадцатое", TargetRecipient, "", 0, nil); err == nil {
		t.Error("11th message must be rate limited")
	}
	_ = tx.Rollback()
}

func TestRateLimitConcurrent(t *testing.T) {
	svc, d := newChat(t)
	a, _, _ := seedCycle(t, d)
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted := 0
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, err := d.BeginTx(ctx, nil)
			if err != nil {
				return
			}
			if _, _, err := svc.Send(ctx, tx, a, "сообщение", TargetRecipient, "", 0, nil); err == nil {
				if cerr := tx.Commit(); cerr == nil {
					mu.Lock()
					accepted++
					mu.Unlock()
				}
			} else {
				_ = tx.Rollback()
			}
		}()
	}
	wg.Wait()
	if accepted > 10 {
		t.Errorf("accepted %d messages concurrently, want <= 10", accepted)
	}
}

func TestReplyToForeignConversationRejected(t *testing.T) {
	svc, d := newChat(t)
	a, b, c := seedCycle(t, d)
	ctx := context.Background()
	// A→B message.
	tx, _ := d.BeginTx(ctx, nil)
	msgID, _, _ := svc.Send(ctx, tx, a, "привет", TargetRecipient, "", 0, nil)
	_ = tx.Commit()
	// C must not reply to that conversation.
	if err := svc.MarkDelivered(ctx, d, msgID, true); err != nil {
		t.Fatal(err)
	}
	tx, _ = d.BeginTx(ctx, nil)
	if _, _, err := svc.Send(ctx, tx, c, "перехват", TargetRecipient, "", 0, &msgID); err == nil {
		t.Error("reply to foreign conversation must be rejected")
	}
	_ = tx.Rollback()
	// B (correct recipient) may reply.
	tx, _ = d.BeginTx(ctx, nil)
	if _, _, err := svc.Send(ctx, tx, b, "ответ", TargetSanta, "", 0, &msgID); err != nil {
		t.Errorf("valid reply rejected: %v", err)
	}
	_ = tx.Rollback()
}

func TestMessagingAfterGameEnd(t *testing.T) {
	svc, d := newChat(t)
	a, _, _ := seedCycle(t, d)
	ctx := context.Background()
	if _, err := d.Exec(`UPDATE games SET status='FINISHED' WHERE id=(SELECT game_id FROM participants WHERE id=?)`, a); err != nil {
		t.Fatal(err)
	}
	tx, _ := d.BeginTx(ctx, nil)
	if _, _, err := svc.Send(ctx, tx, a, "привет", TargetRecipient, "", 0, nil); err == nil {
		t.Error("messaging after game end must be rejected")
	}
	_ = tx.Rollback()
}

func TestMessageLengthLimit(t *testing.T) {
	svc, d := newChat(t)
	a, _, _ := seedCycle(t, d)
	ctx := context.Background()
	tx, _ := d.BeginTx(ctx, nil)
	if _, _, err := svc.Send(ctx, tx, a, strings.Repeat("б", 2001), TargetRecipient, "", 0, nil); err == nil {
		t.Error("over-limit message must be rejected")
	}
	_ = tx.Rollback()
}

func TestHistory(t *testing.T) {
	svc, d := newChat(t)
	a, b, _ := seedCycle(t, d)
	ctx := context.Background()
	tx, _ := d.BeginTx(ctx, nil)
	first, _, err := svc.Send(ctx, tx, a, "первое", TargetRecipient, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := svc.Send(ctx, tx, a, "второе", TargetRecipient, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{first, second} {
		if err := svc.MarkDelivered(ctx, tx, id, true); err != nil {
			t.Fatal(err)
		}
	}
	_ = tx.Commit()
	tx, _ = d.BeginTx(ctx, nil)
	hist, err := svc.History(ctx, tx, b, SideFromSanta)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 2 {
		t.Fatalf("history = %d items", len(hist))
	}
	if hist[0].Text != "первое" || hist[0].Direction != "from" {
		t.Errorf("hist[0] = %+v", hist[0])
	}
	_ = tx.Rollback()
}

func TestConversationVisibility(t *testing.T) {
	s, d := newChat(t)
	a, b, c := seedCycle(t, d)
	ctx := t.Context()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	q, _, err := s.Send(ctx, tx, a, "вопрос", TargetRecipient, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.History(ctx, tx, b, SideFromSanta); err != nil || len(got) != 0 {
		t.Fatalf("pending visible: %v %v", got, err)
	}
	if _, _, err := s.Send(ctx, tx, b, "ответ", TargetSanta, "", 0, &q); err == nil {
		t.Fatal("pending message accepted as a reply target")
	}
	if err := s.MarkDelivered(ctx, tx, q, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Send(ctx, tx, b, "ответ", TargetSanta, "pic", 0, &q); err != nil {
		t.Fatal(err)
	}
	other, _, err := s.Send(ctx, tx, c, "другой диалог", TargetSanta, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkDelivered(ctx, tx, other, true); err != nil {
		t.Fatal(err)
	}
	got, err := s.History(ctx, tx, b, SideFromSanta)
	if err != nil || len(got) != 2 || got[0].Text != "вопрос" || got[1].Text != "ответ" || got[1].PhotoFileID != "pic" {
		t.Fatalf("Santa thread: %v %v", got, err)
	}
	got, err = s.History(ctx, tx, b, SideToRecipient)
	if err != nil || len(got) != 1 || got[0].Text != "другой диалог" {
		t.Fatalf("recipient thread: %v %v", got, err)
	}
}

package chat

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
)

// TestSendToSantaRoutesToGiver is the C2 regression: a message intended for
// the participant's own Santa must reach the giver, not the recipient.
func TestSendToSantaRoutesToGiver(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	clk := clock.NewFake(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	svc := NewService(d.DB, clk, nil)
	ctx := context.Background()

	// A→B→C→A (participant p0 gives to p1, etc.)
	future := time.Now().Add(720 * time.Hour).UnixMilli()
	res, _ := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','ACTIVE','UTC',?, ?,1,1)`, future, future)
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
	for i := 0; i < 3; i++ {
		if _, err := d.Exec(`INSERT INTO assignments (game_id, giver_id, receiver_id, created_at) VALUES (?,?,?,1)`, gameID, pids[i], pids[(i+1)%3]); err != nil {
			t.Fatal(err)
		}
	}
	b := pids[1]
	// B writes to their own Santa (A).
	tx, _ := d.BeginTx(ctx, nil)
	if _, _, err := svc.Send(ctx, tx, b, "Секретная записка", TargetSanta, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	// The notification must go to A (p0), not C (B's recipient, p2).
	var chatID int64
	if err := d.QueryRow(`SELECT telegram_chat_id FROM notifications WHERE type='CHAT'`).Scan(&chatID); err != nil {
		t.Fatal(err)
	}
	var aChat int64
	if err := d.QueryRow(`SELECT u.telegram_id FROM participants p JOIN users u ON u.id=p.user_id WHERE p.id=?`, pids[0]).Scan(&aChat); err != nil {
		t.Fatal(err)
	}
	if chatID != aChat {
		t.Fatalf("to-Santa message delivered to chat %d, want giver chat %d", chatID, aChat)
	}
	// Sender is the counterpart's santa here? No: B is A's recipient, so the
	// template must be incoming_from_recipient.
	var tpl string
	_ = d.QueryRow(`SELECT template_id FROM notifications WHERE type='CHAT'`).Scan(&tpl)
	if tpl != "chat.incoming_from_recipient" {
		t.Errorf("template = %q", tpl)
	}
	// Payload must not contain the giver identity beyond the display name,
	// and for from_santa direction must contain no sender name at all (I1).
	var payload string
	_ = d.QueryRow(`SELECT payload FROM notifications WHERE type='CHAT'`).Scan(&payload)
	if strings.Contains(payload, "@") || strings.Contains(payload, "2001") {
		t.Errorf("payload leaks identity: %s", payload)
	}
	_ = ctx
}

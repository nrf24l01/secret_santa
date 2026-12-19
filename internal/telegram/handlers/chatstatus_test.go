package handlers

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/telegram"
)

// statusRecorder records edit calls so tests can assert the status line flow.
type statusRecorder struct {
	mockSender
	mu      sync.Mutex
	edits   []string
	sentIDs []int64
}

func (s *statusRecorder) EditMessage(_ context.Context, _, _ int64, html string, _ telegram.InlineKeyboard) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.edits = append(s.edits, html)
	return nil
}

func (s *statusRecorder) SendMessage(_ context.Context, chatID int64, html string, _ telegram.InlineKeyboard) (int64, error) {
	s.mu.Lock()
	s.sentIDs = append(s.sentIDs, int64(len(s.sentIDs)+100))
	s.mu.Unlock()
	return s.mockSender.SendMessage(context.Background(), chatID, html, nil)
}

// TestChatStatusEditFlow: the compose prompt is captured, and after the user
// replies the prompt itself is edited to "Сообщение — в очереди." — no
// separate "Сообщение в очереди." message is sent.
func TestChatStatusEditFlow(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	rec := &statusRecorder{}
	h, err := NewHub(d, clk, rec, []int64{500, 501}, []int64{900}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Seed an active game with a drawn pair so the chat channel exists.
	future := time.Now().Add(720 * time.Hour).UnixMilli()
	res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','ACTIVE','UTC',?, ?,1,1)`, future, future)
	if err != nil {
		t.Fatal(err)
	}
	gameID, _ := res.LastInsertId()
	var pids []int64
	for i := int64(0); i < 2; i++ {
		var uid int64
		if err := d.QueryRow(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, 'n', 1, 1) RETURNING id`, 2600+i).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		res2, err := d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (?, ?, 'REGISTERED', 1)`, gameID, uid)
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := res2.LastInsertId()
		pids = append(pids, pid)
	}
	if _, err := d.Exec(`INSERT INTO assignments (game_id, giver_id, receiver_id, created_at) VALUES (?,?,?,1)`, gameID, pids[0], pids[1]); err != nil {
		t.Fatal(err)
	}

	// User opens the compose prompt.
	if err := h.HandleEnvelope(ctx, telegram.Envelope{
		ChatID: 2600, Type: "callback", CallbackData: "chat:to_recipient",
		From: telegram.User{ID: 2600, DisplayName: "n"},
	}); err != nil {
		t.Fatal(err)
	}
	// The prompt session exists; the prompt capture happens in Flush
	// (HandleEnvelope already flushed) with a real Telegram message ID from
	// the recorder.
	var payload string
	if err := d.QueryRow(`SELECT s.payload FROM user_sessions s JOIN users u ON u.id=s.user_id WHERE u.telegram_id=2600`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "|") {
		t.Fatalf("prompt capture missing, payload = %q", payload)
	}

	// User sends a reply.
	if err := h.HandleEnvelope(ctx, telegram.Envelope{
		ChatID: 2600, Type: "message", Text: "привет",
		From: telegram.User{ID: 2600, DisplayName: "n"},
	}); err != nil {
		t.Fatal(err)
	}
	// The prompt must have been edited into the queued status; no extra
	// "Сообщение в очереди" message may have been sent.
	rec.mu.Lock()
	defer rec.mu.Unlock()
	foundEdit := false
	for _, e := range rec.edits {
		if strings.Contains(e, "Отправим ваше сообщение") && strings.Contains(e, "привет") && strings.Contains(e, "минут") {
			foundEdit = true
		}
	}
	if !foundEdit {
		t.Errorf("prompt must be edited to the queued status echoing the text, edits: %v", rec.edits)
	}
	if strings.Contains(rec.last, "Отправляем ваше сообщение") {
		t.Errorf("queued status must not be sent as a new message: %q", rec.last)
	}
}

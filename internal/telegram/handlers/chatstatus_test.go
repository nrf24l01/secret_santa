package handlers

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/telegram"
)

type panelRecorder struct {
	mockSender
	sends              int
	edited, deleted    []int64
	failEdit, failSend bool
	kb                 telegram.InlineKeyboard
}

func (r *panelRecorder) SendMessage(_ context.Context, chatID int64, text string, kb telegram.InlineKeyboard) (int64, error) {
	if r.failSend {
		return 0, errors.New("unavailable")
	}
	r.sends++
	r.chat, r.last, r.kb = chatID, text, kb
	return int64(100 + r.sends), nil
}

func (r *panelRecorder) EditMessage(_ context.Context, chatID, id int64, text string, kb telegram.InlineKeyboard) error {
	if r.failEdit {
		return errors.New("message missing")
	}
	r.edited = append(r.edited, id)
	r.chat, r.last, r.kb = chatID, text, kb
	return nil
}

func (r *panelRecorder) DeleteMessage(_ context.Context, _, id int64) error {
	r.deleted = append(r.deleted, id)
	return nil
}

func TestWishlistPanelLifecycle(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	seedRegGame(t, d, clk)
	r := &panelRecorder{}
	h.sender = r
	update := func(env Envelope) error {
		env.ChatID, env.From.ID = 777, 777
		env.From.DisplayName = "Имя"
		return h.HandleEnvelope(t.Context(), env)
	}
	if err := update(Envelope{Type: "callback", CallbackMsgID: 75, CallbackData: "btn:join"}); err != nil {
		t.Fatal(err)
	}
	if err := update(Envelope{Type: "message", MessageID: 76, Text: "Чай & кофе"}); err != nil {
		t.Fatal(err)
	}
	if r.sends != 0 || !slices.Equal(r.edited, []int64{75, 75}) || !slices.Equal(r.deleted, []int64{76}) || !strings.Contains(r.last, "Пожелания сохранены") {
		t.Fatalf("panel: %+v", r)
	}
	r.failEdit = true
	if err := update(Envelope{Type: "callback", CallbackMsgID: 75, CallbackData: "btn:edit_wishes"}); err != nil {
		t.Fatal(err)
	}
	if r.sends != 1 || !slices.Equal(r.deleted, []int64{76, 75}) || !strings.Contains(r.last, "Чай &amp; кофе") {
		t.Fatalf("replacement: %+v", r)
	}
	r.failSend = true
	if err := update(Envelope{Type: "message", MessageID: 102, Text: "Кофе"}); err == nil || len(r.deleted) != 2 {
		t.Fatalf("lost input on failed display: %v %+v", err, r)
	}
}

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

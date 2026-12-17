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
	"santa/internal/session"
	"santa/internal/telegram"
)

// mockSender accessor for assertions on the concrete type.
func senderText(m Sender) string {
	if ms, ok := m.(*mockSender); ok {
		return ms.text()
	}
	return ""
}

func newHarness(t *testing.T) (*Hub, *db.DB, *clock.Fake, *mockSender) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	sender := &mockSender{}
	h, err := NewHub(d, clk, sender, []int64{500, 501}, []int64{900}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return h, d, clk, sender
}

// mockSender records sent messages instead of calling Telegram.
type mockSender struct {
	mu    sync.Mutex
	last  string
	chat  int64
	calls int
}

func (m *mockSender) SendMessage(_ context.Context, chatID int64, html string, kb telegram.InlineKeyboard) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last = html
	for _, row := range kb {
		for _, b := range row {
			m.last += "\n[" + b.Text + "]"
		}
	}
	m.chat = chatID
	m.calls++
	return 1, nil
}

func (m *mockSender) SendPhoto(_ context.Context, chatID int64, _ string, caption string, _ telegram.InlineKeyboard) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last = caption
	m.chat = chatID
	m.calls++
	return 1, nil
}

func (m *mockSender) EditMessage(_ context.Context, chatID, _ int64, html string, _ telegram.InlineKeyboard) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last = html
	m.chat = chatID
	m.calls++
	return nil
}

func (m *mockSender) AnswerCallback(_ context.Context, _ string, _ string) error { return nil }

func (m *mockSender) text() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last
}

func seedRegGame(t *testing.T, d *db.DB, clk *clock.Fake) int64 {
	t.Helper()
	now := clk.Now().UnixMilli()
	res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, budget, created_at, updated_at) VALUES ('Тайный Санта','REGISTRATION','UTC',?, ?, '1500 ₽', ?, ?)`,
		now+24*3600*1000, now+72*3600*1000, now, now)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func seedUser(t *testing.T, d *db.DB, telegramID int64) int64 {
	t.Helper()
	res, err := d.Exec(`INSERT INTO users (telegram_id, display_name, username, created_at, updated_at) VALUES (?, 'Иван', 'ivan', 1, 1)`, telegramID)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestStartInvitationDuringRegistration(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	seedRegGame(t, d, clk)
	env := Envelope{
		ChatID: 777, Type: "message", Text: "/start",
		From: User{ID: 777, DisplayName: "Иван", Username: "ivan"},
	}
	if err := h.HandleEnvelope(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	out := senderText(h.sender)
	for _, want := range []string{"Тайный Санта", "Регистрация до", "Участвуешь?"} {
		if !strings.Contains(out, want) {
			t.Errorf("invitation missing %q in:\n%s", want, out)
		}
	}
}

func TestJoinRegistersAndShowsWishesPrompt(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	seedRegGame(t, d, clk)
	seedUser(t, d, 777)
	env := Envelope{ChatID: 777, Type: "callback", CallbackData: "reg:join", From: User{ID: 777, DisplayName: "Иван"}}
	if err := h.HandleEnvelope(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	out := senderText(h.sender)
	if !strings.Contains(out, "Ты в списке.") {
		t.Errorf("missing registration confirmation:\n%s", out)
	}
	// Admin notification queued (three admin chats).
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE type='MEMBERSHIP'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("admin notifications = %d, want 3", n)
	}
	// Duplicate click is idempotent.
	env2 := Envelope{ChatID: 777, Type: "callback", CallbackData: "reg:join", From: User{ID: 777, DisplayName: "Иван"}}
	if err := h.HandleEnvelope(t.Context(), env2); err != nil {
		t.Fatal(err)
	}
	var n2 int
	_ = d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE type='MEMBERSHIP'`).Scan(&n2)
	if n2 != 3 {
		t.Errorf("notifications after duplicate click = %d, want 3", n2)
	}
}

func TestSessionPersistsAndExpiryRejected(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	seedRegGame(t, d, clk)
	seedUser(t, d, 777)
	// Join then start wish input.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "callback", CallbackData: "reg:join", From: User{ID: 777}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "callback", CallbackData: "wish:edit", From: User{ID: 777}})
	// Session should exist.
	sess, err := h.sessions.Get(t.Context(), userIDFor(t, d, 777))
	if err != nil || sess.State != session.StateAwaitingWishlist {
		t.Fatalf("session: %+v err=%v", sess, err)
	}
	// Free text is saved as the wishlist.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "message", Text: "Книга и чай", From: User{ID: 777}})
	var content string
	if err := d.QueryRow(`SELECT content FROM wishlist_revisions ORDER BY id DESC LIMIT 1`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != "Книга и чай" {
		t.Errorf("wishlist = %q", content)
	}
	// Expired session: set then advance the clock.
	_ = h.sessions.Set(t.Context(), userIDFor(t, d, 777), session.StateAwaitingWishlist, "", 0)
	clk.Advance(31 * time.Minute)
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "message", Text: "поздний ввод", From: User{ID: 777}})
	var count int
	_ = d.QueryRow(`SELECT COUNT(*) FROM wishlist_revisions`).Scan(&count)
	if count != 1 {
		t.Errorf("expired session must be rejected: revisions = %d", count)
	}
}

func userIDFor(t *testing.T, d *db.DB, telegramID int64) int64 {
	t.Helper()
	var id int64
	if err := d.QueryRow(`SELECT id FROM users WHERE telegram_id=?`, telegramID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestStaleCallbackFromPriorGameRejected(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	gameID := seedRegGame(t, d, clk)
	seedUser(t, d, 777)
	// Callback referencing a nonexistent (old) game ID.
	env := Envelope{ChatID: 777, Type: "callback", CallbackData: "adm:cancel_game:" + itoa(gameID+100), From: User{ID: 500}}
	if err := h.HandleEnvelope(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	// Nothing mutated.
	var n int
	_ = d.QueryRow(`SELECT COUNT(*) FROM games WHERE status='CANCELLED'`).Scan(&n)
	if n != 0 {
		t.Error("stale callback mutated state")
	}
}

func TestSuperAdminScreensDeniedToAdmins(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	seedRegGame(t, d, clk)
	// Ordinary admin (500) requests super-admin dashboard.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 500, Type: "message", Text: "/superadmin", From: User{ID: 500}})
	if strings.Contains(senderText(h.sender), "Ограничения") {
		t.Error("ordinary admin must not see super-admin dashboard")
	}
	// Crafted callback also denied.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 500, Type: "callback", CallbackData: "sadm:rules", From: User{ID: 500}})
	if strings.Contains(senderText(h.sender), "Кому может дарить") {
		t.Error("crafted callback must not leak rule screens")
	}
	// Super-admin (900) does get it.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 900, Type: "message", Text: "/superadmin", From: User{ID: 900}})
	if !strings.Contains(senderText(h.sender), "Ограничения распределения") {
		t.Errorf("super-admin denied: %s", senderText(h.sender))
	}
}

func TestAdminBroadcastPreviewAndConfirm(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	gameID := seedRegGame(t, d, clk)
	seedUser(t, d, 777)
	// Register a participant.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "callback", CallbackData: "reg:join", From: User{ID: 777}})
	// Admin enters broadcast text.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 500, Type: "message", Text: "/broadcast", From: User{ID: 500}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 500, Type: "message", Text: "Встреча 28 декабря в 18:00.", From: User{ID: 500}})
	// Preview shown; confirm queues the announcement.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 500, Type: "callback", CallbackData: "adm:broadcast_confirm", From: User{ID: 500}})
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notifications WHERE type='ANNOUNCEMENT'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("announcement notifications = %d, want 1", n)
	}
	_ = gameID
}

func TestReloadTemplatesAdminOnly(t *testing.T) {
	h, _, _, _ := newHarness(t)
	// Participant denied.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "message", Text: "/reload_templates", From: User{ID: 777}})
	if strings.Contains(senderText(h.sender), "перезагружены") {
		t.Error("participant must not reload templates")
	}
	// Admin allowed.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 500, Type: "message", Text: "/reload_templates", From: User{ID: 500}})
	if !strings.Contains(senderText(h.sender), "перезагружены") {
		t.Errorf("admin reload failed: %s", senderText(h.sender))
	}
}

func TestActiveGameMenuShowsAssignment(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	gameID := seedRegGame(t, d, clk)
	seedUser(t, d, 777)
	seedUser(t, d, 888)
	// Two registered users.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "callback", CallbackData: "reg:join", From: User{ID: 777}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 888, Type: "callback", CallbackData: "reg:join", From: User{ID: 888}})
	// A third user to reach minimum.
	seedUser(t, d, 999)
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 999, Type: "callback", CallbackData: "reg:join", From: User{ID: 999}})
	// Draw.
	if _, err := d.Exec(`UPDATE games SET status='WAITING' WHERE id=?`, gameID); err != nil {
		t.Fatal(err)
	}
	fp, err := h.drawSvc.FingerprintOf(t.Context(), d.DB, gameID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := h.drawSvc.StartGame(t.Context(), d.DB, 500, fp)
	if err != nil || out.Result != "OK" {
		t.Fatalf("draw: %+v err=%v", out, err)
	}
	// User menu shows the assignment.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "message", Text: "/start", From: User{ID: 777}})
	out2 := senderText(h.sender)
	if !strings.Contains(out2, "Ты даришь подарок:") {
		t.Errorf("active menu missing assignment:\n%s", out2)
	}
	if !strings.Contains(out2, "Написать получателю") {
		t.Errorf("active menu missing chat buttons:\n%s", out2)
	}
}

func TestFinishedGameReadOnlyAssignment(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	gameID := seedRegGame(t, d, clk)
	seedUser(t, d, 777)
	seedUser(t, d, 888)
	seedUser(t, d, 999)
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "callback", CallbackData: "reg:join", From: User{ID: 777}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 888, Type: "callback", CallbackData: "reg:join", From: User{ID: 888}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 999, Type: "callback", CallbackData: "reg:join", From: User{ID: 999}})
	if _, err := d.Exec(`UPDATE games SET status='WAITING' WHERE id=?`, gameID); err != nil {
		t.Fatal(err)
	}
	fp, _ := h.drawSvc.FingerprintOf(t.Context(), d.DB, gameID)
	if _, err := h.drawSvc.StartGame(t.Context(), d.DB, 500, fp); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE games SET status='FINISHED', finished_at=? WHERE id=?`, clk.Now().UnixMilli(), gameID); err != nil {
		t.Fatal(err)
	}
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "message", Text: "/start", From: User{ID: 777}})
	out := senderText(h.sender)
	if !strings.Contains(out, "Игра завершена") {
		t.Errorf("finished menu:\n%s", out)
	}
	if !strings.Contains(out, "Твой получатель") {
		t.Errorf("finished game must keep own assignment readable:\n%s", out)
	}
}

func TestCommandDescriptionsFromBundle(t *testing.T) {
	h, _, _, _ := newHarness(t)
	if h.bundle.Get().CmdDescription("start") == "" || h.bundle.Get().CmdDescription("superadmin") == "" {
		t.Fatal("command descriptions must come from templates")
	}
}

func TestUnregisteredAfterClosure(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	gameID := seedRegGame(t, d, clk)
	seedUser(t, d, 777)
	// Close registration.
	if _, err := d.Exec(`UPDATE games SET status='WAITING' WHERE id=?`, gameID); err != nil {
		t.Fatal(err)
	}
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "message", Text: "/start", From: User{ID: 777}})
	if !strings.Contains(senderText(h.sender), "Регистрация закончилась") {
		t.Errorf("closed registration message:\n%s", senderText(h.sender))
	}
	_ = clk
}

func TestNoGameMessage(t *testing.T) {
	h, _, _, _ := newHarness(t)
	seedUser(t, h.db, 777)
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "message", Text: "/start", From: User{ID: 777}})
	if !strings.Contains(senderText(h.sender), "Сейчас игры нет") {
		t.Errorf("no-game message:\n%s", senderText(h.sender))
	}
}

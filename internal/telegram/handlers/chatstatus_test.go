package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/telegram"
	"santa/internal/worker"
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
		if strings.Contains(e, "Переписка с получателем") && strings.Index(e, "привет") > 0 && strings.Index(e, "Отправка") > strings.Index(e, "привет") {
			foundEdit = true
		}
	}
	if !foundEdit {
		t.Errorf("prompt must be edited to the queued status echoing the text, edits: %v", rec.edits)
	}
	if strings.Contains(rec.last, "Отправка") {
		t.Errorf("queued status must not be sent as a new message: %q", rec.last)
	}
}

func testConversation(t *testing.T) (*Hub, *panelRecorder, *clock.Fake) {
	t.Helper()
	h, d, clk, _ := newHarness(t)
	r := &panelRecorder{}
	h.sender = r
	g := seedRegGame(t, d, clk)
	if _, err := d.Exec(`UPDATE games SET status='ACTIVE'`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		uid := seedUser(t, d, int64(700+i))
		if _, err := d.Exec(`INSERT INTO participants(id,game_id,user_id,status,updated_at) VALUES(?,?,?,'REGISTERED',1)`, i, g, uid); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 3; i++ {
		if _, err := d.Exec(`INSERT INTO assignments(id,game_id,giver_id,receiver_id,created_at) VALUES(?,?,?,?,1)`, i, g, i, i%3+1); err != nil {
			t.Fatal(err)
		}
	}
	return h, r, clk
}

func press(t *testing.T, h *Hub, actor, msg int64, data string) {
	t.Helper()
	if err := h.HandleEnvelope(t.Context(), Envelope{Type: "callback", ChatID: actor, From: User{ID: actor}, CallbackMsgID: msg, CallbackData: data}); err != nil {
		t.Fatal(err)
	}
}

func panelAction(t *testing.T, r *panelRecorder, prefix string) string {
	t.Helper()
	for _, row := range r.kb {
		if len(row) != 1 || row[0].Text == "" {
			t.Fatalf("invalid button %v", row)
		}
		if strings.HasPrefix(row[0].Data, prefix) {
			return row[0].Data
		}
	}
	t.Fatalf("no %q button: %v", prefix, r.kb)
	return ""
}

func TestConversationPanelAndDelivery(t *testing.T) {
	h, r, clk := testConversation(t)
	ctx := t.Context()
	press(t, h, 701, 80, "btn:chat_recipient")
	if !strings.Contains(r.last, "Переписка с получателем") || !strings.Contains(r.last, "фото") {
		t.Fatal(r.last)
	}
	if err := h.HandleEnvelope(ctx, Envelope{ChatID: 701, From: User{ID: 701}, Type: "message", MessageID: 81, Text: "Размер <M>?"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.last, "Размер &lt;M&gt;?") || r.sends != 0 || !slices.Equal(r.deleted, []int64{81}) {
		t.Fatalf("panel after input: %+v", r)
	}
	plus := panelAction(t, r, "chat:delay:")
	now := panelAction(t, r, "chat:sendnow:")
	due := func() int64 {
		var at int64
		if err := h.db.QueryRow("SELECT COALESCE(next_attempt_at,0) FROM notifications WHERE type='CHAT'").Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	base := due()
	press(t, h, 702, 41, now)
	press(t, h, 702, 41, "chat:reply:1")
	if due() != base || strings.Contains(r.last, "Размер") {
		t.Fatal("recipient controlled or read pending message")
	}
	press(t, h, 701, 80, plus)
	if due() != base+3600000 {
		t.Fatal("delay was not extended")
	}
	press(t, h, 701, 80, panelAction(t, r, "chat:earlier:"))
	if due() != base {
		t.Fatal("delay was not restored")
	}
	h, err := NewHub(h.db, clk, r, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := worker.NewOutbox(h.db.DB, r, func(_ context.Context, id string, p json.RawMessage) (string, error) { return h.RenderPayload(id, p) }, clk, nil)
	w.SetOnDelivered(h.ChatDelivered)
	if err := w.ProcessOnce(ctx); err != nil || r.sends != 0 {
		t.Fatalf("early send: %v", err)
	}
	press(t, h, 701, 80, now)
	if err := w.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if r.sends != 1 || r.chat != 701 || r.edited[len(r.edited)-1] != 80 || !strings.Contains(r.last, "Отправлено") || !strings.Contains(r.last, "Размер") {
		t.Fatalf("terminal update: %+v", r)
	}
	press(t, h, 702, 101, "chat:reply:1")
	if !strings.Contains(r.last, "Переписка с Сантой") || !strings.Contains(r.last, "В ответ на") {
		t.Fatal(r.last)
	}
	if err := h.HandleEnvelope(ctx, Envelope{ChatID: 702, From: User{ID: 702}, Type: "message", MessageID: 102, PhotoFileID: "photo", Caption: "Вот размер"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.last, "Размер &lt;M&gt;?") || !strings.Contains(r.last, "Вот размер") || !strings.Contains(r.last, "Фото") {
		t.Fatal(r.last)
	}
	press(t, h, 702, 101, "btn:back")
	n := len(r.edited)
	clk.Advance(31 * time.Minute)
	if err := w.ProcessOnce(ctx); err != nil || n != len(r.edited) {
		t.Fatalf("delivery overwrote menu: %v", err)
	}
}

func TestLatestHistoryPage(t *testing.T) {
	h, r, _ := testConversation(t)
	for i := 1; i <= 55; i++ {
		if _, err := h.db.Exec(`INSERT INTO chat_messages(assignment_id,sender_participant_id,recipient_participant_id,content,created_at,delivery_state)
			VALUES (1,1,2,?,?,'SENT')`, fmt.Sprintf("запись %02d ", i)+strings.Repeat("я", 1000), i); err != nil {
			t.Fatal(err)
		}
	}
	press(t, h, 702, 87, "chat:to_santa")
	if !strings.Contains(r.last, "запись 55") {
		t.Fatal("latest missing")
	}
	for pages := 0; pages < 55; pages++ {
		if len([]rune(r.last)) > 4096 || r.sends != 0 {
			t.Fatal("history did not fit one edit")
		}
		if strings.Contains(r.last, "запись 01") {
			return
		}
		press(t, h, 702, 87, panelAction(t, r, "chat:page:"))
	}
	t.Fatal("oldest message inaccessible")
}

func TestIncomingTextMovesOpenThreadToBottom(t *testing.T) {
	h, r, clk := testConversation(t)
	ctx := t.Context()
	if _, err := h.db.Exec(`INSERT INTO chat_messages(assignment_id,sender_participant_id,recipient_participant_id,content,created_at,delivery_state)
		VALUES(1,2,1,'первое',1,'SENT')`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.chatSvc.Send(ctx, h.db, 1, "ответ", 0, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	w := worker.NewOutbox(h.db.DB, r, func(_ context.Context, id string, p json.RawMessage) (string, error) { return h.RenderPayload(id, p) }, clk, nil)
	w.SetOnDelivered(h.ChatDelivered)
	clk.Advance(10 * time.Minute)
	press(t, h, 702, 65, "chat:to_santa")
	clk.Advance(20 * time.Minute)
	if err := w.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if r.sends != 1 || !slices.Equal(r.deleted, []int64{65}) || r.chat != 702 || !strings.Contains(r.last, "первое") || !strings.Contains(r.last, "ответ") {
		t.Fatalf("incoming notification left old thread behind: %+v", r)
	}
	panelAction(t, r, "chat:reply:")
	if !strings.Contains(r.last, "Напиши сообщение") {
		t.Fatal("moving panel discarded a live prompt")
	}
	if err := h.HandleEnvelope(ctx, Envelope{ChatID: 702, From: User{ID: 702}, Type: "message", MessageID: 102, Text: "принято"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.last, "принято") || !slices.Contains(r.deleted, 102) {
		t.Fatalf("moved prompt refused input: %+v", r)
	}
}

func TestLongPhotoReplyFitsTelegramCaption(t *testing.T) {
	h, _, _, _ := newHarness(t)
	caption := strings.Repeat("я", 1024)
	payload, err := json.Marshal(map[string]string{"Text": caption, "PhotoFileID": "file", "ReplyToText": strings.Repeat("в", 2000)})
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.RenderPayload("chat.incoming_from_santa", payload)
	if err != nil || !strings.Contains(got, caption) || len([]rune(got)) > 1024 {
		t.Fatalf("caption length %d, err=%v", len([]rune(got)), err)
	}
}

func TestReplySurvivesHistoryPaging(t *testing.T) {
	h, r, _ := testConversation(t)
	for i := 1; i <= 16; i++ {
		if _, err := h.db.Exec(`INSERT INTO chat_messages(assignment_id,sender_participant_id,recipient_participant_id,content,created_at,delivery_state)
			VALUES (1,1,2,?,?,'SENT')`, fmt.Sprintf("вопрос %02d", i), i); err != nil {
			t.Fatal(err)
		}
	}
	press(t, h, 702, 30, "chat:reply:1")
	press(t, h, 702, 30, panelAction(t, r, "chat:page:"))
	press(t, h, 702, 30, panelAction(t, r, "chat:page:"))
	if !strings.Contains(r.last, "В ответ на: «вопрос 01»") {
		t.Fatal(r.last)
	}
	if err := h.HandleEnvelope(t.Context(), Envelope{ChatID: 702, From: User{ID: 702}, Type: "message", MessageID: 31, Text: "да"}); err != nil {
		t.Fatal(err)
	}
	var reply int64
	if err := h.db.QueryRow("SELECT reply_to_id FROM chat_messages WHERE content='да'").Scan(&reply); err != nil || reply != 1 {
		t.Fatalf("missing reply: %d %v", reply, err)
	}
}

func TestExpiredComposeDoesNotLoseInput(t *testing.T) {
	h, r, clk := testConversation(t)
	press(t, h, 702, 30, "chat:to_santa")
	clk.Advance(31 * time.Minute)
	if err := h.HandleEnvelope(t.Context(), Envelope{ChatID: 702, From: User{ID: 702}, Type: "message", MessageID: 31, Text: "Просрочено"}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(r.deleted, 31) || !strings.Contains(r.last, "не отправлено") {
		t.Fatalf("no recovery: %+v", r)
	}
	panelAction(t, r, "chat:to_santa")
}

func TestFailedSwitchNeverArmsInvisibleRecipient(t *testing.T) {
	h, r, _ := testConversation(t)
	press(t, h, 702, 30, "chat:to_recipient")
	r.failEdit, r.failSend = true, true
	if err := h.HandleEnvelope(t.Context(), Envelope{ChatID: 702, From: User{ID: 702}, Type: "callback", CallbackMsgID: 30, CallbackData: "chat:to_santa"}); err == nil {
		t.Fatal("expected display failure")
	}
	r.failEdit, r.failSend = false, false
	if err := h.HandleEnvelope(t.Context(), Envelope{ChatID: 702, From: User{ID: 702}, Type: "message", MessageID: 31, Text: "личное"}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM chat_messages").Scan(&count); err != nil || count != 0 || slices.Contains(r.deleted, 31) {
		t.Fatalf("invisible recipient accepted input: %v, count %d", err, count)
	}
}

func TestFailedWishPromptDoesNotCaptureChatText(t *testing.T) {
	h, r, _ := testConversation(t)
	press(t, h, 702, 30, "chat:to_recipient")
	r.failEdit, r.failSend = true, true
	if err := h.HandleEnvelope(t.Context(), Envelope{ChatID: 702, From: User{ID: 702}, Type: "callback", CallbackMsgID: 30, CallbackData: "btn:edit_wishes"}); err == nil {
		t.Fatal("expected display failure")
	}
	var count int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM user_sessions").Scan(&count); err != nil || count != 0 {
		t.Fatalf("invisible wishlist prompt active: %v, count %d", err, count)
	}
}

func TestLateDeliveryDoesNotRedisplayExpiredPrompt(t *testing.T) {
	h, r, clk := testConversation(t)
	press(t, h, 702, 30, "chat:to_santa")
	if _, _, err := h.chatSvc.Send(t.Context(), h.db, 1, "вопрос", 0, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	w := worker.NewOutbox(h.db.DB, r, func(_ context.Context, id string, p json.RawMessage) (string, error) { return h.RenderPayload(id, p) }, clk, nil)
	w.SetOnDelivered(h.ChatDelivered)
	clk.Advance(31 * time.Minute)
	if err := w.ProcessOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.last, "Напиши сообщение") {
		t.Fatal(r.last)
	}
	panelAction(t, r, "chat:to_santa")
}

func TestPhotoInputStaysAvailableAbovePanel(t *testing.T) {
	h, r, _ := testConversation(t)
	press(t, h, 702, 30, "chat:to_santa")
	if err := h.HandleEnvelope(t.Context(), Envelope{ChatID: 702, From: User{ID: 702}, Type: "message", MessageID: 31, PhotoFileID: "file", Caption: "цвет"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.deleted, []int64{30}) || r.sends != 1 || !strings.Contains(r.last, "цвет") {
		t.Fatalf("photo or panel lost: %+v", r)
	}
}

func TestLateDeliveryKeepsReplyTarget(t *testing.T) {
	h, r, clk := testConversation(t)
	ctx := t.Context()
	if _, _, err := h.chatSvc.Send(ctx, h.db, 1, "задержанный вопрос", 0, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	for i := 0; i < 16; i++ {
		if _, err := h.db.Exec(`INSERT INTO chat_messages(assignment_id,sender_participant_id,recipient_participant_id,content,created_at,delivered_at,delivery_state)
			VALUES (1,1,2,'другой вопрос',?,?,'SENT')`, clk.Now().UnixMilli(), clk.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	press(t, h, 702, 65, "chat:to_santa")
	w := worker.NewOutbox(h.db.DB, r, func(_ context.Context, id string, p json.RawMessage) (string, error) { return h.RenderPayload(id, p) }, clk, nil)
	w.SetOnDelivered(h.ChatDelivered)
	clk.Advance(30 * time.Minute)
	if err := w.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if action := panelAction(t, r, "chat:reply:"); action != "chat:reply:1" || !strings.Contains(r.last, "задержанный вопрос") {
		t.Fatalf("reply action %s targets a different delivery", action)
	}
}

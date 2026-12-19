package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/domain"
	"santa/internal/telegram"
	"santa/internal/telegram/handlers"
	"santa/internal/worker"
)

// TestFullLifecycle exercises create → register → draw → chat → wish diff →
// ready → finish on a real temporary SQLite database (spec section 20.2).
func TestFullLifecycle(t *testing.T) {
	sent := atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":1,"type":"private"}}}`)
	}))
	defer srv.Close()
	tg, err := telegram.New("T", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "santa.db")
	d, err := db.Open(dbPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	hub, err := handlers.NewHub(d, clk, tg, []int64{500}, []int64{900}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	env := func(chatID int64, text string, from int64) telegram.Envelope {
		return telegram.Envelope{ChatID: chatID, Type: "message", Text: text, From: telegram.User{ID: from, DisplayName: "Юзер" + fmt.Sprint(from)}}
	}
	cb := func(chatID int64, data string, from int64) telegram.Envelope {
		return telegram.Envelope{ChatID: chatID, Type: "callback", CallbackData: data, From: telegram.User{ID: from, DisplayName: "Юзер" + fmt.Sprint(from)}}
	}

	// Admin creates game and opens registration.
	if err := hub.HandleEnvelope(ctx, env(500, "/create_game", 500)); err != nil {
		t.Fatal(err)
	}
	if err := hub.HandleEnvelope(ctx, cb(500, "adm:set_reg_deadline", 500)); err != nil {
		t.Fatal(err)
	}
	if err := hub.HandleEnvelope(ctx, env(500, "25.12.2026 18:00", 500)); err != nil {
		t.Fatal(err)
	}
	if err := hub.HandleEnvelope(ctx, cb(500, "adm:set_gift_deadline", 500)); err != nil {
		t.Fatal(err)
	}
	if err := hub.HandleEnvelope(ctx, env(500, "28.12.2026 18:00", 500)); err != nil {
		t.Fatal(err)
	}
	if err := hub.HandleEnvelope(ctx, cb(500, "adm:open_registration", 500)); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := d.QueryRow(`SELECT status FROM games ORDER BY id DESC LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(domain.StatusRegistration) {
		t.Fatalf("status = %q", status)
	}

	// Three users join; duplicate clicks are idempotent.
	for _, uid := range []int64{100, 200, 300} {
		if err := hub.HandleEnvelope(ctx, cb(uid, "reg:join", uid)); err != nil {
			t.Fatal(err)
		}
		if err := hub.HandleEnvelope(ctx, cb(uid, "reg:join", uid)); err != nil {
			t.Fatal(err)
		}
	}
	var registered int
	if err := d.QueryRow(`SELECT COUNT(*) FROM participants WHERE status='REGISTERED'`).Scan(&registered); err != nil {
		t.Fatal(err)
	}
	if registered != 3 {
		t.Fatalf("registered = %d, want 3 (duplicates must be idempotent)", registered)
	}

	// One user saves a wishlist.
	if err := hub.HandleEnvelope(ctx, cb(100, "wish:edit", 100)); err != nil {
		t.Fatal(err)
	}
	if err := hub.HandleEnvelope(ctx, env(100, "Книга и настольная игра", 100)); err != nil {
		t.Fatal(err)
	}

	// Draw via admin confirmation.
	if err := hub.HandleEnvelope(ctx, cb(500, "adm:start_game", 500)); err != nil {
		t.Fatal(err)
	}
	if err := hub.HandleEnvelope(ctx, cb(500, "adm:draw_confirm", 500)); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT status FROM games ORDER BY id DESC LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(domain.StatusActive) {
		t.Fatalf("status after draw = %q", status)
	}
	var assignments int
	if err := d.QueryRow(`SELECT COUNT(*) FROM assignments`).Scan(&assignments); err != nil {
		t.Fatal(err)
	}
	if assignments != 3 {
		t.Fatalf("assignments = %d, want 3", assignments)
	}

	// Restart persistence: reopen the DB; assignments survive.
	d.Close()
	d2, err := db.Open(dbPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	var assignments2 int
	if err := d2.QueryRow(`SELECT COUNT(*) FROM assignments`).Scan(&assignments2); err != nil {
		t.Fatal(err)
	}
	if assignments2 != 3 {
		t.Fatalf("assignments lost after restart: %d", assignments2)
	}
	hub2, err := handlers.NewHub(d2, clk, tg, []int64{500}, []int64{900}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Anonymous chat: A writes recipient, recipient replies.
	if err := hub2.HandleEnvelope(ctx, cb(100, "chat:to_recipient", 100)); err != nil {
		t.Fatal(err)
	}
	if err := hub2.HandleEnvelope(ctx, env(100, "Какой у тебя размер?", 100)); err != nil {
		t.Fatal(err)
	}
	var msgID int64
	if err := d2.QueryRow(`SELECT id FROM chat_messages ORDER BY id DESC LIMIT 1`).Scan(&msgID); err != nil {
		t.Fatal(err)
	}
	// Find the message's recipient chat and have them reply.
	outbox := worker.NewOutbox(d2.DB, tg, func(_ context.Context, id string, data json.RawMessage) (string, error) {
		return hub2.RenderPayload(id, data)
	}, clk, nil)
	outbox.SetOnDelivered(func(ctx context.Context, id int64, ok bool) {
		if !ok {
			t.Fatal("chat delivery failed")
		}
		if _, err := d2.ExecContext(ctx, `UPDATE chat_messages SET delivery_state='SENT' WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
	})
	clk.Advance(30 * time.Minute)
	if err := outbox.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var recipientTG int64
	if err := d2.QueryRow(`
		SELECT u.telegram_id FROM chat_messages m
		JOIN participants p ON p.id = m.recipient_participant_id
		JOIN users u ON u.id = p.user_id WHERE m.id=?`, msgID).Scan(&recipientTG); err != nil {
		t.Fatal(err)
	}
	if err := hub2.HandleEnvelope(ctx, cb(recipientTG, "chat:reply:"+fmt.Sprint(msgID), recipientTG)); err != nil {
		t.Fatal(err)
	}
	if err := hub2.HandleEnvelope(ctx, env(recipientTG, "Ношу L.", recipientTG)); err != nil {
		t.Fatal(err)
	}
	var replies int
	if err := d2.QueryRow(`SELECT COUNT(*) FROM chat_messages WHERE reply_to_id IS NOT NULL`).Scan(&replies); err != nil {
		t.Fatal(err)
	}
	if replies != 1 {
		t.Fatalf("replies = %d, want 1", replies)
	}

	// Wishlist change after draw notifies the giver (diff stream).
	if err := hub2.HandleEnvelope(ctx, cb(100, "wish:edit", 100)); err != nil {
		t.Fatal(err)
	}
	if err := hub2.HandleEnvelope(ctx, env(100, "Книга, чай и носки", 100)); err != nil {
		t.Fatal(err)
	}
	var wlNotifs int
	if err := d2.QueryRow(`SELECT COUNT(*) FROM notifications WHERE type='WISHLIST'`).Scan(&wlNotifs); err != nil {
		t.Fatal(err)
	}
	if wlNotifs != 1 {
		t.Fatalf("wishlist notifications = %d, want 1", wlNotifs)
	}

	// Photo message through the anonymous channel.
	if err := hub2.HandleEnvelope(ctx, cb(100, "chat:to_recipient", 100)); err != nil {
		t.Fatal(err)
	}
	if err := hub2.HandleEnvelope(ctx, telegram.Envelope{ChatID: 100, Type: "message", Text: "фото", PhotoFileID: "AgAC-test-photo", From: telegram.User{ID: 100, DisplayName: "Юзер100"}}); err != nil {
		t.Fatal(err)
	}
	var photoID string
	if err := d2.QueryRow(`SELECT photo_file_id FROM chat_messages ORDER BY id DESC LIMIT 1`).Scan(&photoID); err != nil {
		t.Fatal(err)
	}
	if photoID != "AgAC-test-photo" {
		t.Fatalf("photo not stored: %q", photoID)
	}

	// Finish the game.
	if err := hub2.HandleEnvelope(ctx, cb(500, "adm:finish_game", 500)); err != nil {
		t.Fatal(err)
	}
	if err := d2.QueryRow(`SELECT status FROM games ORDER BY id DESC LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(domain.StatusFinished) {
		t.Fatalf("status after finish = %q", status)
	}

	// A new game can be created after a terminal game.
	if err := hub2.HandleEnvelope(ctx, env(500, "/create_game", 500)); err != nil {
		t.Fatal(err)
	}
	var games int
	if err := d2.QueryRow(`SELECT COUNT(*) FROM games`).Scan(&games); err != nil {
		t.Fatal(err)
	}
	if games != 2 {
		t.Fatalf("games = %d, want 2", games)
	}
	_ = sent.Load()
}

// rawUpdate decodes a raw JSON update into the library model.
func rawUpdate(data string) models.Update {
	var u models.Update
	if err := json.Unmarshal([]byte(data), &u); err != nil {
		panic(err)
	}
	return u
}

// currentGameRow is a helper used above.
func currentGameRow(t *testing.T, d *db.DB) domain.Game {
	t.Helper()
	var g domain.Game
	var status string
	if err := d.QueryRow(`SELECT id, title, status FROM games ORDER BY id DESC LIMIT 1`).Scan(&g.ID, &g.Title, &status); err != nil {
		t.Fatal(err)
	}
	g.Status = domain.GameStatus(status)
	return g
}

// TestDuplicateUpdatesProcessedOnce covers durable dedup through the router
// with real SQLite (spec section 20.2).
func TestDuplicateUpdatesProcessedOnce(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "santa.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	calls := 0
	router := telegram.NewRouter(d.DB, func(_ context.Context, _ telegram.DBTX, _ telegram.Envelope) error {
		calls++
		return nil
	}, nil)
	u := rawUpdate(`{"update_id":1,"message":{"message_id":1,"date":1,"chat":{"id":9,"type":"private"},"from":{"id":9,"first_name":"X"},"text":"/start"}}`)
	for i := 0; i < 3; i++ {
		if err := router.Handle(t.Context(), u); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("handler ran %d times for the same update", calls)
	}
}

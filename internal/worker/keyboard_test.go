package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/telegram"
)

// TestOutboxDeliversKeyboard is the C3 regression: notifications carrying a
// keyboard must send the inline buttons to Telegram.
func TestOutboxDeliversKeyboard(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 8192)
		n, _ := r.Body.Read(buf)
		mu.Lock()
		bodies = append(bodies, string(buf[:n]))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true,"result":{"message_id":5,"date":1,"chat":{"id":1,"type":"private"}}}`))
	}))
	defer srv.Close()

	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	client, err := telegram.New("T", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	renderer := func(_ context.Context, templateID string, _ json.RawMessage) (string, error) {
		return "текст", nil
	}
	ob := NewOutbox(d.DB, client, renderer, clock.NewFake(nowBase), nil)

	// Enqueue with the reply keyboard (chat message id 42).
	nid, err := Enqueue(context.Background(), d.DB, Notification{
		GameID: 1, TelegramChatID: 42, Type: "CHAT", TemplateID: "chat.incoming_from_santa",
		Payload: []byte(`{}`), Idempotency: "kb1",
		Keyboard: KB([]telegram.Button{{Text: "Ответить", Data: "chat:reply:42"}}),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = nid
	if err := ob.ProcessOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(bodies, "\n")
	if !strings.Contains(joined, "chat:reply:42") {
		t.Errorf("keyboard not delivered, body: %s", joined)
	}
	if !strings.Contains(joined, "Ответить") {
		t.Errorf("button caption missing: %s", joined)
	}
	_ = time.Now
}

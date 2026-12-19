package telegram

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func newMockAPI(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func okJSON(w http.ResponseWriter, result any) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"ok":true,"result":%s}`, mustJSON(result))
}

func TestSendMessageBuildsCustomAPIPath(t *testing.T) {
	var gotPath string
	srv := newMockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		okJSON(w, map[string]any{"message_id": 1})
	})
	c, err := New("SECRET-TOKEN", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.SendMessage(context.Background(), 42, "привет", nil); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/botSECRET-TOKEN/sendMessage" {
		t.Errorf("path = %q", gotPath)
	}
}

func TestSendMessageErrorHidesToken(t *testing.T) {
	srv := newMockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"ok":false,"description":"internal error"}`)
	})
	c, _ := New("SECRET-TOKEN", srv.URL, nil)
	_, err := c.SendMessage(context.Background(), 42, "привет", nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "SECRET-TOKEN") || strings.Contains(err.Error(), "http") {
		t.Errorf("error leaks token or URL: %v", err)
	}
}

func TestLongMessageSplits(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := newMockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		okJSON(w, map[string]any{"message_id": calls})
	})
	c, _ := New("T", srv.URL, nil)
	long := strings.Repeat("строка\n", 700) // 4900 chars
	if _, err := c.SendMessage(context.Background(), 42, long, nil); err != nil {
		t.Fatal(err)
	}
	if calls < 2 {
		t.Errorf("expected split into multiple messages, got %d call(s)", calls)
	}
}

func TestAnswerCallbackQuery(t *testing.T) {
	var gotPath string
	srv := newMockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		okJSON(w, true)
	})
	c, _ := New("T", srv.URL, nil)
	if err := c.AnswerCallback(context.Background(), "cbid", "ок"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/botT/answerCallbackQuery" {
		t.Errorf("path = %q", gotPath)
	}
}

func TestSplitHTML(t *testing.T) {
	if parts := SplitHTML(strings.Repeat("&amp;", 1500)+"\n\nСтатус", 4096); len(parts) != 1 {
		t.Fatal("escaped input split a single panel")
	}
	parts := SplitHTML(strings.Repeat("абзац\n", 1000), 4096)
	if len(parts) < 2 {
		t.Fatalf("expected split, got %d", len(parts))
	}
	for _, p := range parts {
		if len([]rune(p)) > 4096 {
			t.Errorf("part too long: %d", len([]rune(p)))
		}
	}
	joined := strings.Join(parts, "\n")
	if strings.Count(joined, "абзац") != 1000 {
		t.Error("content lost during split")
	}
}

func TestSplitHTMLKeepsTagsBalanced(t *testing.T) {
	text := "<b>жирный</b>\n" + strings.Repeat("строка\n", 700) + "<i>конец</i>"
	parts := SplitHTML(text, 4096)
	for i, p := range parts {
		if strings.Count(p, "<b>") != strings.Count(p, "</b>") {
			t.Errorf("part %d: unbalanced <b>: %s", i, p[:min(80, len(p))])
		}
	}
}

// TestEditMessageSendsKeyboard is the regression for lost buttons: an
// editMessageText call must carry the reply keyboard (Telegram replaces the
// whole message markup on edit).
func TestEditMessageSendsKeyboard(t *testing.T) {
	var mu sync.Mutex
	var body string
	srv := newMockAPI(t, func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 8192)
		n, _ := r.Body.Read(buf)
		mu.Lock()
		body = string(buf[:n])
		mu.Unlock()
		okJSON(w, map[string]any{"message_id": 1})
	})
	c, err := New("T", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	kb := InlineKeyboard{{{Text: "Назад", Data: "btn:back"}}}
	if err := c.EditMessage(context.Background(), 42, 10, "новый текст", kb); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(body, "btn:back") || !strings.Contains(body, "inline_keyboard") {
		t.Errorf("keyboard not sent with edit, body: %s", body)
	}
}

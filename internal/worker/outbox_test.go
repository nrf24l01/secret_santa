package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/telegram"
)

var nowBase = time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)

type testEnv struct {
	db       *db.DB
	outbox   *Outbox
	server   *httptest.Server
	calls    atomic.Int32
	clock    *clock.Fake
	failCode atomic.Int32 // 0=ok, 500, 429
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })

	env := &testEnv{db: d, clock: clock.NewFake(nowBase)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.calls.Add(1)
		switch env.failCode.Load() {
		case 500:
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"ok":false,"error_code":500,"description":"internal error"}`)
		case 429:
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 3","parameters":{"retry_after":3}}`)
		case 403:
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`)
		default:
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":77,"date":1,"chat":{"id":1,"type":"private"}}}`)
		}
	}))
	t.Cleanup(srv.Close)
	env.server = srv

	client, err := telegram.New("T", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	renderer := func(_ context.Context, templateID string, _ json.RawMessage) (string, error) {
		return "текст:" + templateID, nil
	}
	env.outbox = NewOutbox(d.DB, client, renderer, env.clock, nil)
	return env
}

func TestOutboxSendsQueued(t *testing.T) {
	env := newEnv(t)
	ctx := context.Background()
	nid, err := Enqueue(ctx, env.db, Notification{
		GameID: 1, TelegramChatID: 42, Type: "TEST", TemplateID: "chat.sent",
		Payload:     json.RawMessage(`{}`),
		Idempotency: "k1",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = nid
	if err := env.outbox.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var status string
	var msgID *int64
	if err := env.db.QueryRow(`SELECT status, telegram_message_id FROM notifications WHERE idempotency_key='k1'`).Scan(&status, &msgID); err != nil {
		t.Fatal(err)
	}
	if status != "SENT" {
		t.Errorf("status = %q", status)
	}
	if msgID == nil || *msgID != 77 {
		t.Errorf("telegram_message_id = %v", msgID)
	}
}

func TestOutboxIdempotentEnqueue(t *testing.T) {
	env := newEnv(t)
	ctx := context.Background()
	n := Notification{GameID: 1, TelegramChatID: 42, Type: "TEST", TemplateID: "chat.sent", Payload: json.RawMessage(`{}`), Idempotency: "k1"}
	if _, err := Enqueue(ctx, env.db, n); err != nil {
		t.Fatal(err)
	}
	if _, err := Enqueue(ctx, env.db, n); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM notifications`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("count = %d, want 1", count)
	}
}

func TestOutboxRetriesTransient(t *testing.T) {
	env := newEnv(t)
	env.failCode.Store(500)
	ctx := context.Background()
	var outcomes []bool
	env.outbox.SetOnDelivered(func(_ context.Context, _ int64, ok bool) { outcomes = append(outcomes, ok) })
	n := Notification{GameID: 1, TelegramChatID: 42, Type: "CHAT", TemplateID: "chat.sent", ReplyRef: 1, StatusMsgID: 42, Payload: json.RawMessage(`{}`), Idempotency: "k1"}
	if _, err := Enqueue(ctx, env.db, n); err != nil {
		t.Fatal(err)
	}
	if err := env.outbox.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var status string
	var attempts int
	var nextAt *int64
	if err := env.db.QueryRow(`SELECT status, attempts, next_attempt_at FROM notifications`).Scan(&status, &attempts, &nextAt); err != nil {
		t.Fatal(err)
	}
	if status != "PENDING" || attempts != 1 {
		t.Errorf("status=%q attempts=%d", status, attempts)
	}
	if nextAt == nil || *nextAt <= nowBase.UnixMilli() {
		t.Errorf("next_attempt_at = %v, want future", nextAt)
	}
	// After backoff elapses, delivery succeeds.
	env.failCode.Store(0)
	env.clock.Advance(10 * time.Minute)
	if err := env.outbox.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := env.db.QueryRow(`SELECT status FROM notifications`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "SENT" {
		t.Errorf("status after recovery = %q", status)
	}
	if len(outcomes) != 1 || !outcomes[0] || env.calls.Load() != 2 {
		t.Fatalf("transient failure marked final or edited recipient: %v, calls=%d", outcomes, env.calls.Load())
	}
}

func TestChatSendNowDoesNotFlushOrWaitForDelayedMessage(t *testing.T) {
	e := newEnv(t)
	for i, at := range []int64{nowBase.Add(time.Hour).UnixMilli(), nowBase.UnixMilli()} {
		if _, err := Enqueue(t.Context(), e.db, Notification{GameID: 1, TelegramChatID: 42, Type: "CHAT", TemplateID: "chat.incoming_from_santa", StreamKey: "chat_1", Sequence: int64(i + 1), ReplyRef: int64(i + 1), Idempotency: fmt.Sprint(i), NextAttemptAtMs: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.outbox.ProcessOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	var sent int64
	if err := e.db.QueryRow("SELECT reply_ref FROM notifications WHERE status='SENT'").Scan(&sent); err != nil || sent != 2 || e.calls.Load() != 1 {
		t.Fatalf("sent %d: %v", sent, err)
	}
}

func TestOutboxRateLimitRespected(t *testing.T) {
	env := newEnv(t)
	env.failCode.Store(429)
	ctx := context.Background()
	n := Notification{GameID: 1, TelegramChatID: 42, Type: "TEST", TemplateID: "chat.sent", Payload: json.RawMessage(`{}`), Idempotency: "k1"}
	_, _ = Enqueue(ctx, env.db, n)
	if err := env.outbox.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var nextAt *int64
	if err := env.db.QueryRow(`SELECT next_attempt_at FROM notifications`).Scan(&nextAt); err != nil {
		t.Fatal(err)
	}
	if nextAt == nil || *nextAt < nowBase.Add(3*time.Second).UnixMilli() {
		t.Errorf("next_attempt_at ignores retry_after: %v", nextAt)
	}
}

func TestOutboxPermanentFailure(t *testing.T) {
	env := newEnv(t)
	// A chat-blocked style error (library maps 403 to permanent).
	env.failCode.Store(403)
	ctx := context.Background()
	n := Notification{GameID: 1, TelegramChatID: 42, Type: "TEST", TemplateID: "chat.sent", Payload: json.RawMessage(`{}`), Idempotency: "k1"}
	_, _ = Enqueue(ctx, env.db, n)
	if err := env.outbox.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var status string
	var attempts int
	var lastErr *string
	if err := env.db.QueryRow(`SELECT status, attempts, last_error FROM notifications`).Scan(&status, &attempts, &lastErr); err != nil {
		t.Fatal(err)
	}
	if status != "FAILED" {
		t.Errorf("status = %q, want FAILED", status)
	}
	if lastErr == nil || strings.Contains(*lastErr, "403") || len(*lastErr) > 40 {
		t.Errorf("last_error not sanitized: %v", lastErr)
	}
}

func TestOutboxStreamOrdering(t *testing.T) {
	env := newEnv(t)
	ctx := context.Background()
	base := Notification{GameID: 1, TelegramChatID: 42, Type: "TEST", TemplateID: "chat.sent", Payload: json.RawMessage(`{}`), StreamKey: "s1"}
	n1, n2 := base, base
	n1.Idempotency, n1.Sequence = "k1", int64(1)
	n2.Idempotency, n2.Sequence = "k2", int64(2)
	if _, err := Enqueue(ctx, env.db, n1); err != nil {
		t.Fatal(err)
	}
	if _, err := Enqueue(ctx, env.db, n2); err != nil {
		t.Fatal(err)
	}
	// Move seq 1 to far future (simulating a pending predecessor).
	if _, err := env.db.Exec(`UPDATE notifications SET next_attempt_at = ? WHERE idempotency_key='k1'`, nowBase.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := env.outbox.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var sent2 string
	if err := env.db.QueryRow(`SELECT status FROM notifications WHERE idempotency_key='k2'`).Scan(&sent2); err != nil {
		t.Fatal(err)
	}
	if sent2 != "PENDING" {
		t.Errorf("seq 2 sent before seq 1: status %q", sent2)
	}
}

func TestOutboxLeaseRecovery(t *testing.T) {
	env := newEnv(t)
	ctx := context.Background()
	n := Notification{GameID: 1, TelegramChatID: 42, Type: "TEST", TemplateID: "chat.sent", Payload: json.RawMessage(`{}`), Idempotency: "k1"}
	_, _ = Enqueue(ctx, env.db, n)
	// Simulate a crashed worker: PROCESSING with expired lease.
	if _, err := env.db.Exec(`UPDATE notifications SET status='PROCESSING', lease_until=? WHERE idempotency_key='k1'`, nowBase.Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := env.outbox.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := env.db.QueryRow(`SELECT status FROM notifications`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "SENT" {
		t.Errorf("expired lease not recovered: %q", status)
	}
}

func TestOutboxCancelForGame(t *testing.T) {
	env := newEnv(t)
	ctx := context.Background()
	n := Notification{GameID: 1, TelegramChatID: 42, Type: "TEST", TemplateID: "chat.sent", Payload: json.RawMessage(`{}`), Idempotency: "k1"}
	_, _ = Enqueue(ctx, env.db, n)
	if err := CancelForGame(ctx, env.db.DB, 1); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := env.db.QueryRow(`SELECT status FROM notifications`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "CANCELLED" {
		t.Errorf("status = %q", status)
	}
}

func TestOutboxConcurrentWorkersSendOnce(t *testing.T) {
	env := newEnv(t)
	ctx := context.Background()
	n := Notification{GameID: 1, TelegramChatID: 42, Type: "TEST", TemplateID: "chat.sent", Payload: json.RawMessage(`{}`), Idempotency: "k1"}
	_, _ = Enqueue(ctx, env.db, n)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = env.outbox.ProcessOnce(ctx)
		}()
	}
	wg.Wait()
	var sent int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM notifications WHERE telegram_message_id IS NOT NULL`).Scan(&sent); err != nil {
		t.Fatal(err)
	}
	if sent != 1 {
		t.Errorf("sent count = %d, want 1", sent)
	}
}

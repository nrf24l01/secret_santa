package telegram

import (
	"context"
	"path/filepath"
	"testing"

	"santa/internal/db"
)

func tempDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func msgUpdate(id int64, chatType string, text string) map[string]any {
	return map[string]any{
		"update_id": id,
		"message": map[string]any{
			"message_id": id,
			"chat":       map[string]any{"id": 500, "type": chatType},
			"from":       map[string]any{"id": 777, "first_name": "Иван", "username": "ivan"},
			"text":       text,
		},
	}
}

func cbUpdate(id int64, data string) map[string]any {
	return map[string]any{
		"update_id": id,
		"callback_query": map[string]any{
			"id":   "cb" + itoa(id),
			"from": map[string]any{"id": 777, "first_name": "Иван", "username": "ivan"},
			"message": map[string]any{
				"message_id": 10,
				"date":       1700000000,
				"chat":       map[string]any{"id": 500, "type": "private"},
			},
			"data": data,
		},
	}
}

func itoa(i int64) string {
	return fmtInt(i)
}

func TestRouterDeduplicatesUpdates(t *testing.T) {
	d := tempDB(t)
	calls := 0
	r := NewRouter(d.DB, func(_ context.Context, _ DBTX, env Envelope) error {
		calls++
		return nil
	}, nil)
	for i := 0; i < 3; i++ {
		if err := r.Handle(t.Context(), rawUpdate(msgUpdate(1, "private", "/start"))); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Errorf("handler called %d times for duplicate updates", calls)
	}
}

func TestRouterIgnoresNonPrivateChats(t *testing.T) {
	d := tempDB(t)
	calls := 0
	r := NewRouter(d.DB, func(_ context.Context, _ DBTX, env Envelope) error {
		calls++
		return nil
	}, nil)
	if err := r.Handle(t.Context(), rawUpdate(msgUpdate(1, "group", "/start"))); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Error("group update must be ignored")
	}
}

func TestRouterRoutesCommandsAndCallbacks(t *testing.T) {
	d := tempDB(t)
	var lastEnvelope Envelope
	r := NewRouter(d.DB, func(_ context.Context, _ DBTX, env Envelope) error {
		lastEnvelope = env
		return nil
	}, nil)
	if err := r.Handle(t.Context(), rawUpdate(cbUpdate(2, "wish:edit:3"))); err != nil {
		t.Fatal(err)
	}
	if lastEnvelope.CallbackData != "wish:edit:3" {
		t.Errorf("callback envelope: %+v", lastEnvelope)
	}
	if lastEnvelope.From.ID != 777 {
		t.Errorf("from: %+v", lastEnvelope.From)
	}
	if err := r.Handle(t.Context(), rawUpdate(msgUpdate(3, "private", "текст"))); err != nil || lastEnvelope.MessageID != 3 {
		t.Fatalf("missing input message ID: %+v %v", lastEnvelope, err)
	}
}

func TestRouterUpsertsUserProfile(t *testing.T) {
	d := tempDB(t)
	r := NewRouter(d.DB, func(_ context.Context, _ DBTX, env Envelope) error { return nil }, nil)
	if err := r.Handle(t.Context(), rawUpdate(msgUpdate(1, "private", "/start"))); err != nil {
		t.Fatal(err)
	}
	var name string
	var tgID int64
	if err := d.QueryRow(`SELECT display_name, telegram_id FROM users LIMIT 1`).Scan(&name, &tgID); err != nil {
		t.Fatal(err)
	}
	if name != "Иван" || tgID != 777 {
		t.Errorf("user row: %q %d", name, tgID)
	}
}

func TestRouterHandlerErrorDoesNotMarkProcessed(t *testing.T) {
	d := tempDB(t)
	calls := 0
	r := NewRouter(d.DB, func(_ context.Context, _ DBTX, env Envelope) error {
		calls++
		if calls == 1 {
			return context.DeadlineExceeded
		}
		return nil
	}, nil)
	_ = r.Handle(t.Context(), rawUpdate(msgUpdate(1, "private", "/start")))
	if err := r.Handle(t.Context(), rawUpdate(msgUpdate(1, "private", "/start"))); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("failed update must be redelivered, calls = %d", calls)
	}
}

package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
)

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func fmtInt(i int64) string {
	return strconv.FormatInt(i, 10)
}

// rawUpdate converts a JSON map into a models.Update.
func rawUpdate(m map[string]any) models.Update {
	var u models.Update
	b, _ := json.Marshal(m)
	_ = json.Unmarshal(b, &u)
	return u
}

func updateJSON(id int64, text string) map[string]any {
	return map[string]any{
		"update_id": id,
		"message": map[string]any{
			"message_id": id,
			"chat":       map[string]any{"id": 100 + id, "type": "private"},
			"from":       map[string]any{"id": 100 + id, "first_name": "Тест", "username": "u" + fmt.Sprint(id)},
			"text":       text,
		},
	}
}

// TestPollerFetchesAndAdvances: poller delivers updates to the handler and
// the next request uses offset = last accepted update id + 1.
func TestPollerFetchesAndAdvances(t *testing.T) {
	var mu sync.Mutex
	var offsets []int64
	polled := make(chan struct{}, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/botT/getUpdates" {
			var params struct {
				Offset int64 `json:"offset"`
			}
			_ = json.NewDecoder(r.Body).Decode(&params)
			mu.Lock()
			offsets = append(offsets, params.Offset)
			mu.Unlock()
			select {
			case polled <- struct{}{}:
			default:
			}
			if params.Offset == 0 {
				okJSON(w, []any{updateJSON(1, "/start"), updateJSON(2, "/help")})
			} else {
				// Block the polling loop; the test cancels via context.
				time.Sleep(100 * time.Millisecond)
				okJSON(w, []any{})
			}
			return
		}
		okJSON(w, map[string]any{})
	}))
	defer srv.Close()

	api, err := New("T", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []Envelope
	var muGot sync.Mutex
	h := func(_ context.Context, u models.Update) error {
		env := envelope(u)
		muGot.Lock()
		got = append(got, env)
		muGot.Unlock()
		return nil
	}
	p := NewPoller(api, h, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	p.Run(ctx)

	muGot.Lock()
	defer muGot.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 envelopes, got %d", len(got))
	}
	if got[0].Text != "/start" || got[0].UpdateID != 1 {
		t.Errorf("envelope 0: %+v", got[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(offsets) < 2 || offsets[1] != 3 {
		t.Errorf("offsets = %v, want second poll offset 3", offsets)
	}
}

// TestPollerDoesNotAdvanceOnHandlerError: a failing handler must not
// acknowledge the update; the same update is redelivered.
func TestPollerDoesNotAdvanceOnHandlerError(t *testing.T) {
	var mu sync.Mutex
	var offsets []int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var params struct {
			Offset int64 `json:"offset"`
		}
		_ = json.NewDecoder(r.Body).Decode(&params)
		mu.Lock()
		offsets = append(offsets, params.Offset)
		mu.Unlock()
		if params.Offset == 0 {
			okJSON(w, []any{updateJSON(1, "/start")})
			return
		}
		okJSON(w, []any{})
	}))
	defer srv.Close()

	api, _ := New("T", srv.URL, nil)
	calls := 0
	h := func(_ context.Context, u models.Update) error {
		calls++
		if calls == 1 {
			return errors.New("temporary failure")
		}
		return nil
	}
	p := NewPoller(api, h, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	p.Run(ctx)

	mu.Lock()
	defer mu.Unlock()
	if offsets[1] != 0 {
		t.Errorf("offset advanced past failed update: %v", offsets)
	}
}

package handlers

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/telegram"
)

// TestUserActionLogging is the logging regression: every user action is
// logged as user.action with the actor ID and a privacy-safe category;
// message text and raw callback data (which can contain rule participant
// IDs) must never appear (spec section 16.3).
func TestUserActionLogging(t *testing.T) {
	var buf bytes.Buffer
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h, err := NewHub(d, clk, &mockSender{}, []int64{500, 501}, []int64{900}, logger)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	// A message with secret text (no session → dropped).
	if err := h.HandleEnvelope(ctx, telegram.Envelope{
		ChatID: 777, Type: "message", Text: "СЕКРЕТНЫЙ ТЕКСТ СООБЩЕНИЯ",
		From: telegram.User{ID: 777, DisplayName: "Иван"},
	}); err != nil {
		t.Fatal(err)
	}
	// A callback whose raw data contains participant IDs (rule editing).
	if err := h.HandleEnvelope(ctx, telegram.Envelope{
		ChatID: 900, Type: "callback", CallbackData: "sadm:toggle:12:34:i",
		From: telegram.User{ID: 900, DisplayName: "Супер"},
	}); err != nil {
		t.Fatal(err)
	}
	// A state-changing command.
	if err := h.HandleEnvelope(ctx, telegram.Envelope{
		ChatID: 500, Type: "message", Text: "/admin",
		From: telegram.User{ID: 500, DisplayName: "Админ"},
	}); err != nil {
		t.Fatal(err)
	}

	out := buf.String()
	// Forbidden content must never appear.
	for _, forbidden := range []string{"СЕКРЕТНЫЙ ТЕКСТ", "12:34", "sadm:toggle:12"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("log leaks forbidden content %q:\n%s", forbidden, out)
		}
	}
	// Every update must produce exactly one user.action record with the actor.
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			continue
		}
		if m["event"] == "user.action" {
			records = append(records, m)
		}
	}
	if len(records) != 3 {
		t.Fatalf("user.action records = %d, want 3:\n%s", len(records), out)
	}
	if records[0]["actor"] != float64(777) || records[0]["action"] != "text:ignored" {
		t.Errorf("record 0 = %v", records[0])
	}
	if records[1]["action"] != "sadm:toggle" {
		t.Errorf("callback category must be prefix-only: %v", records[1])
	}
	if records[1]["level"] != "INFO" {
		t.Errorf("mutating action must log at INFO: %v", records[1]["level"])
	}
	if records[2]["action"] != "/admin" || records[2]["level"] != "INFO" {
		t.Errorf("record 2 = %v", records[2])
	}
	_ = os.Getenv
}

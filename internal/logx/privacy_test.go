package logx

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// TestPrivacyNoSecrets asserts forbidden content never appears in logs at
// any level (spec section 16.3).
func TestPrivacyNoSecrets(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, LevelDebug)

	fakeToken := "123456:ABC-SECRET-TOKEN"
	apiErr := `Post "https://api.telegram.org/bot123456:ABC-SECRET-TOKEN/sendMessage": connection refused`
	wishText := "Мой адрес: ул. Ленина 5, пароль 12345"
	senderName := "Александр"
	rawCallback := "sadm:toggle:12:34:i"

	// Simulated error paths with hostile payloads.
	l.Error("outbox.failed", Event("outbox.failed"), Component("outbox"), SafeString("error_kind", SafeErr(errRaw(apiErr))))
	l.Debug("chat.queued", Event("chat.queued"), Component("chat"), SafeString("sender", senderName))
	l.Info("auth.denied", Event("auth.denied"), Component("telegram"), SafeString("action", "stale_callback"))
	l.Debug("wishlist.updated", Event("wishlist.updated"), Component("wishlist"))

	out := buf.String()
	for _, forbidden := range []string{fakeToken, "api.telegram.org", "bot123456", "connection refused", wishText, rawCallback} {
		if strings.Contains(out, forbidden) {
			t.Errorf("log leaks forbidden content %q:\n%s", forbidden, out)
		}
	}
	// Safe fields survive: event names and bounded categories present.
	if !strings.Contains(out, `"event":"outbox.failed"`) {
		t.Errorf("missing required event:\n%s", out)
	}
	if !strings.Contains(out, `"error_kind":"network"`) {
		t.Errorf("missing sanitized category:\n%s", out)
	}
}

// TestJSONLineSafe ensures newlines and control characters cannot inject
// additional log records.
func TestJSONLineSafe(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, LevelDebug)
	l.Info("injection attempt", SafeString("user_input", "line1\nFAKE-RECORD line2\x01"))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("log injection produced %d lines", len(lines))
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil {
		t.Fatalf("log line is not valid JSON: %v", err)
	}
}

// TestLifecycleEventsRequired emits the lifecycle sequence and asserts the
// events and required safe fields appear.
func TestLifecycleEventsRequired(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, LevelInfo)
	comp := Child(l, "app")
	comp.Info("app.starting", Event("app.starting"), Component("app"))
	comp.Info("app.ready", Event("app.ready"), Component("app"))
	comp.Info("app.shutdown.started", Event("app.shutdown.started"), Component("app"))
	comp.Info("app.shutdown.completed", Event("app.shutdown.completed"), Component("app"), Int("duration_ms", 42))
	comp.Info("app.operational_summary", Event("app.operational_summary"), Component("app"), Int("pending_count", 4), Int("failed_count", 1))

	out := buf.String()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad JSON log: %v", err)
		}
		records = append(records, m)
	}
	required := []string{"app.starting", "app.ready", "app.shutdown.started", "app.shutdown.completed", "app.operational_summary"}
	for _, ev := range required {
		found := false
		for _, r := range records {
			if r["event"] == ev {
				found = true
				if _, ok := r["time"]; !ok {
					t.Errorf("event %s missing time field", ev)
				}
				if r["component"] != "app" {
					t.Errorf("event %s missing component", ev)
				}
			}
		}
		if !found {
			t.Errorf("missing lifecycle event %s in:\n%s", ev, out)
		}
	}
}

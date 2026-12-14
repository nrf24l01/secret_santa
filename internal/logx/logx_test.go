package logx

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func capture(t *testing.T, fn func(l Logger)) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	l := New(&buf, LevelDebug)
	fn(l)
	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("log is not valid JSON: %v\nraw: %s", err, buf.String())
	}
	return m
}

func TestJSONFields(t *testing.T) {
	m := capture(t, func(l Logger) {
		l.Info("game.draw.completed", Event("game.draw.completed"), Component("game"), Int("count", 24))
	})
	for _, key := range []string{"time", "level", "msg", "event", "component", "count"} {
		if _, ok := m[key]; !ok {
			t.Errorf("missing field %q in %v", key, m)
		}
	}
	if m["level"] != "INFO" {
		t.Errorf("level = %v", m["level"])
	}
}

func TestChildComponent(t *testing.T) {
	m := capture(t, func(l Logger) {
		Child(l, "outbox").Info("x")
	})
	if m["component"] != "outbox" {
		t.Errorf("component = %v", m["component"])
	}
}

func TestSafeErrClassification(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"context deadline exceeded", "timeout"},
		{"client.QueryRow: too many clients", "db_busy"},
		{`api error 429: Too Many Requests`, "rate_limit"},
		{`api error 403: bot was blocked by the user`, "chat_blocked"},
		{`api error 400: Bad Request: message is too long`, "bad_payload"},
		{`https://api.example.org/botSECRET-TOKEN/sendMessage: connection refused`, "network"},
		{"some random failure", "internal"},
	}
	for _, c := range cases {
		if got := SafeErr(errRaw(c.raw)); got != c.want {
			t.Errorf("SafeErr(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

// errRaw is a raw error string placeholder for the real error type.
type errRaw string

func (e errRaw) Error() string { return string(e) }

func TestSafeErrNeverLeaksRaw(t *testing.T) {
	for _, raw := range []string{
		"https://api.example.org/botSECRET-TOKEN/sendMessage: boom",
		"panic: secret stuff",
	} {
		got := SafeErr(errRaw(raw))
		if strings.Contains(got, "SECRET") || strings.Contains(got, "boom") || strings.Contains(got, "panic") {
			t.Errorf("SafeErr leaks raw content: %q", got)
		}
	}
}

func TestLevelsAndEscaping(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, LevelInfo)
	l.Debug("debug event") // must be filtered
	if strings.Contains(buf.String(), "debug") {
		t.Error("DEBUG leaked at INFO level")
	}
	l.Warn("warn", SafeString("user_input", "line1\nline2\x01"))
	if strings.Contains(buf.String(), "\x01") || strings.Contains(buf.String(), "\nline2") {
		t.Errorf("control chars not sanitized: %s", buf.String())
	}
}

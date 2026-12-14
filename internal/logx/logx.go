// Package logx provides structured JSON logging with redaction helpers.
package logx

import (
	"io"
	"log/slog"
	"strings"
	"time"
)

// Logger is the application logger interface (slog-compatible).
type Logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
	With(args ...any) Logger
}

// Level constants mirror slog levels.
const (
	LevelDebug = slog.LevelDebug
	LevelInfo  = slog.LevelInfo
	LevelWarn  = slog.LevelWarn
	LevelError = slog.LevelError
)

type slogLogger struct {
	l *slog.Logger
}

// New builds a JSON logger writing to w at the given level.
func New(w io.Writer, level slog.Level) Logger {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				t, ok := a.Value.Any().(time.Time)
				if ok {
					return slog.Attr{Key: slog.TimeKey, Value: slog.TimeValue(t.UTC())}
				}
			}
			return a
		},
	})
	return slogLogger{l: slog.New(h)}
}

func (s slogLogger) Debug(msg string, args ...any) { s.l.Debug(msg, args...) }
func (s slogLogger) Info(msg string, args ...any)  { s.l.Info(msg, args...) }
func (s slogLogger) Warn(msg string, args ...any)  { s.l.Warn(msg, args...) }
func (s slogLogger) Error(msg string, args ...any) { s.l.Error(msg, args...) }
func (s slogLogger) With(args ...any) Logger       { return slogLogger{l: s.l.With(args...)} }

// Event returns a stable event identifier attribute.
func Event(name string) slog.Attr { return slog.String("event", name) }

// Component returns the component attribute.
func Component(name string) slog.Attr { return slog.String("component", name) }

// Int returns an integer attribute.
func Int(key string, value int) slog.Attr { return slog.Int(key, value) }

// Child returns a logger with the component attribute attached.
func Child(l Logger, component string) Logger {
	return l.With(slog.String("component", component))
}

// SafeString sanitizes a value used as a log field: control characters and
// newlines are stripped so JSON output stays single-line and injection-safe.
func SafeString(key, value string) slog.Attr {
	clean := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, value)
	return slog.String(key, clean)
}

// SafeErr maps an error to a bounded diagnostic category. Raw error text is
// never returned, so tokens, URLs, and user content cannot leak through it.
func SafeErr(err error) string {
	if err == nil {
		return ""
	}
	s := strings.ToLower(err.Error())
	switch {
	case containsAny(s, "context deadline exceeded", "timeout", "canceled", "cancelled"):
		return "timeout"
	case containsAny(s, "sqlite_busy", "database is locked", "too many clients", "resource temporarily unavailable"):
		return "db_busy"
	case containsAny(s, "429", "too many requests", "rate limit", "flood"):
		return "rate_limit"
	case containsAny(s, "403", "forbidden", "blocked by the user", "chat not found", "kicked"):
		return "chat_blocked"
	case containsAny(s, "400", "bad request", "message is too long", "can't parse entities", "invalid"):
		return "bad_payload"
	case containsAny(s, "connection", "dial", "eof", "broken pipe", "reset", "no such host", "tls"):
		return "network"
	default:
		return "internal"
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

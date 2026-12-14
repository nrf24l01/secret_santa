package messages

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"text/template"
)

// funcMap is the only function set available to templates: pure formatting.
func funcMap() template.FuncMap {
	return template.FuncMap{
		"escape": escapeHTML,
		"date":   formatDate,
		"plural": pluralForms,
	}
}

// escapeHTML escapes text for Telegram HTML (ParseMode=HTML).
func escapeHTML(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
	)
	return r.Replace(s)
}

var russianMonths = [12]string{
	"января", "февраля", "марта", "апреля", "мая", "июня",
	"июля", "августа", "сентября", "октября", "ноября", "декабря",
}

// formatDate renders a timestamp in the given IANA timezone as
// "2 января, 18:00". It accepts int64 (epoch millis) or time.Time.
func formatDate(v any, tzName string) (string, error) {
	t, err := toTime(v)
	if err != nil {
		return "", fmt.Errorf("date: %w", err)
	}
	loc, err := loadTimezone(tzName)
	if err != nil {
		return "", fmt.Errorf("date: unknown timezone")
	}
	local := t.In(loc)
	return fmt.Sprintf("%d %s, %02d:%02d", local.Day(), russianMonths[int(local.Month())-1], local.Hour(), local.Minute()), nil
}

func pluralForms(n int, one, few, many string) string {
	n10 := n % 10
	n100 := n % 100
	switch {
	case n10 == 1 && n100 != 11:
		return one
	case n10 >= 2 && n10 <= 4 && (n100 < 12 || n100 > 14):
		return few
	default:
		return many
	}
}

// joinNames renders an escaped, comma-separated name list.
func joinNames(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = escapeHTML(n)
	}
	return strings.Join(quoted, ", ")
}

// Atomic holds the current bundle and swaps it atomically.
type Atomic struct {
	cur atomic.Pointer[Bundle]
}

// NewAtomic returns an empty holder.
func NewAtomic() *Atomic { return &Atomic{} }

// Get returns the current bundle (nil if none loaded yet).
func (a *Atomic) Get() *Bundle { return a.cur.Load() }

// Swap installs b.
func (a *Atomic) Swap(b *Bundle) { a.cur.Store(b) }

// mustAtoi is an internal helper for tests and templates that take string ints.
func mustAtoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

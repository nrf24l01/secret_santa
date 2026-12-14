package game

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

var (
	relRe = regexp.MustCompile(`^(\d+)(m|h|d)$`)
	absRe = regexp.MustCompile(`^(\d{2})\.(\d{2})\.(\d{4}) (\d{2}):(\d{2})$`)
)

// ParseDeadlineInput parses an absolute `DD.MM.YYYY HH:MM` local time or a
// relative duration (`30m`, `12h`, `3d`, `7d`) against the game timezone.
// Nonexistent local times (DST gaps) are rejected.
func ParseDeadlineInput(input, tzName string, now time.Time) (time.Time, error) {
	loc, err := loadTZ(tzName)
	if err != nil {
		return time.Time{}, fmt.Errorf("game: unknown timezone")
	}
	if m := relRe.FindStringSubmatch(input); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n <= 0 {
			return time.Time{}, fmt.Errorf("game: duration must be positive")
		}
		switch m[2] {
		case "m":
			return now.Add(time.Duration(n) * time.Minute), nil
		case "h":
			return now.Add(time.Duration(n) * time.Hour), nil
		case "d":
			return now.AddDate(0, 0, n), nil
		}
	}
	if m := absRe.FindStringSubmatch(input); m != nil {
		year, _ := strconv.Atoi(m[3])
		month, _ := strconv.Atoi(m[2])
		day, _ := strconv.Atoi(m[1])
		hour, _ := strconv.Atoi(m[4])
		minute, _ := strconv.Atoi(m[5])
		if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 {
			return time.Time{}, fmt.Errorf("game: invalid date or time")
		}
		t := time.Date(year, time.Month(month), day, hour, minute, 0, 0, loc)
		// Roundtrip: a nonexistent local time is shifted forward and its
		// wall clock differs from the requested one.
		if t.Hour() != hour || t.Minute() != minute || t.Day() != day || int(t.Month()) != month {
			return time.Time{}, fmt.Errorf("game: local time does not exist (DST transition); specify an explicit offset")
		}
		return t, nil
	}
	return time.Time{}, fmt.Errorf("game: use DD.MM.YYYY HH:MM or a duration like 30m, 12h, 3d")
}

func loadTZ(name string) (*time.Location, error) {
	if name == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(name)
}

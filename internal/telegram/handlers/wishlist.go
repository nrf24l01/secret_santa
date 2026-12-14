package handlers

import (
	"time"

	"santa/internal/messages"
	"santa/internal/service/game"
)

// parseDeadline adapts the game service parser to handler types.
func parseDeadline(input, tz string, now time.Time) (time.Time, error) {
	return game.ParseDeadlineInput(input, tz, now)
}

// DateDTO is the payload for the date utility template.
type DateDTO = messages.DateDTO

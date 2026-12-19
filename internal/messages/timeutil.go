package messages

import (
	"fmt"
	"time"
)

// _ "time/tzdata" ensures zone lookups work in minimal containers.
import _ "time/tzdata"

// toTime converts a template date argument to time.Time.
func toTime(v any) (time.Time, error) {
	switch t := v.(type) {
	case int64:
		return time.UnixMilli(t), nil
	case int:
		return time.UnixMilli(int64(t)), nil
	case time.Time:
		return t, nil
	default:
		return time.Time{}, fmt.Errorf("unsupported date value")
	}
}

func loadTimezone(name string) (*time.Location, error) {
	if name == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(name)
}

// requiredButtonIDs lists button keys every bundle must provide.
func requiredButtonIDs() []string {
	return []string{
		"join", "decline", "skip",
		"chat_recipient", "chat_santa", "chat_reply", "chat_history",
		"chat_more", "chat_older", "chat_newer", "chat_latest", "chat_sendnow", "chat_delay", "chat_earlier", "chat_next",
		"my_wishes", "edit_wishes", "recipient_wishes", "all_wishes", "delete_wishes",
		"confirm", "cancel", "back", "main_menu",
		"withdraw",
	}
}

// requiredCommandIDs lists command descriptions every bundle must provide.
func requiredCommandIDs() []string {
	return []string{
		// user
		"start", "join", "leave", "wish", "my_wish", "recipient", "ask", "santa",
		"chats", "status", "cancel", "help",
		// admin
		"admin", "create_game", "settings", "open_registration", "close_registration",
		"extend_registration", "users", "kick", "stats", "start_game", "broadcast",
		"retry_notifications", "reload_templates", "finish_game", "cancel_game",
		// super-admin
		"superadmin", "assignment_rules", "check_assignment_rules",
	}
}

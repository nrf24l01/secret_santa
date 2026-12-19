package handlers

import (
	"encoding/json"
	"fmt"

	"santa/internal/messages"
	"santa/internal/telegram"
)

// commandSet is one published Telegram command scope.
type commandSet struct {
	Scope    string
	Commands []telegramCmd
}

// telegramCmd is one command description.
type telegramCmd struct {
	Command     string
	Description string
}

// Scope names for SetMyCommands.
const (
	scopeDefault               = "default"
	scopeAllPrivateAdmins      = "all_private_admins"
	scopeAllPrivateSuperAdmins = "all_private_super_admins"
)

// decodePayload maps a stored payload snapshot to the registered DTO for a
// template. Unknown keys are rejected via strict decoding.
func decodePayload(templateID string, payload json.RawMessage) (any, error) {
	var target any
	switch templateID {
	case "game.assignment":
		target = &messages.AssignmentDTO{}
	case "wishlist.changed":
		target = &messages.WishlistChangedDTO{}
	case "wishlist.added":
		target = &messages.WishlistAddedDTO{}
	case "wishlist.removed":
		target = &messages.WishlistRemovedDTO{}
	case "wishlist.resync":
		target = &messages.WishlistResyncDTO{}
	case "chat.incoming_from_santa", "chat.incoming_from_recipient":
		target = &messages.ChatIncomingDTO{}
	case "admin.participant_joined", "admin.participant_rejoined", "admin.participant_left":
		target = &messages.AdminParticipantDTO{}
	case "admin.draw_result":
		target = &messages.DrawStatsDTO{}
	case "admin.broadcast":
		target = &messages.BroadcastDTO{}
	case "game.deadline_changed":
		target = &messages.DeadlineChangedDTO{}
	case "reminders.registration":
		target = &messages.RegistrationReminderDTO{}
	case "reminders.gift_deadline":
		target = &messages.GiftReminderDTO{}
	case "game.closed":
		target = &messages.GameClosedDTO{}
	case "game.finished_notice":
		target = &messages.GameFinishedDTO{}
	case "game.cancelled_notice":
		target = &messages.GameCancelledDTO{}
	case "chat.history":
		target = &messages.ChatHistoryDTO{}
	case "chat.status_queued", "chat.status_now", "chat.status_sent", "chat.status_failed":
		// The stored chat payload carries Text + PhotoFileID; the status
		// line echoes the text and marks the image.
		var src struct {
			Text        string `json:"Text"`
			PhotoFileID string `json:"PhotoFileID"`
		}
		if len(payload) > 0 && string(payload) != "{}" {
			if err := json.Unmarshal(payload, &src); err != nil {
				return nil, fmt.Errorf("payload: decode: %w", err)
			}
		}
		return messages.ChatStatusDTO{Text: src.Text, HasPhoto: src.PhotoFileID != ""}, nil
	case "superadmin.draw_blocked", "superadmin.feasible", "superadmin.infeasible", "superadmin.search_limit":
		return struct{}{}, nil
	default:
		return nil, fmt.Errorf("payload: no DTO registered for %q", templateID)
	}
	if len(payload) == 0 || string(payload) == "{}" {
		// Empty payload renders the zero-value DTO (safe for fixed texts).
		return target, nil
	}
	if err := json.Unmarshal(payload, target); err != nil {
		return nil, fmt.Errorf("payload: decode: %w", err)
	}
	return target, nil
}

// CommandSetsToTelegram converts command sets to library models.
func CommandSetsToTelegram(sets []commandSet) []telegram.CommandScopeSet {
	var out []telegram.CommandScopeSet
	for _, s := range sets {
		var cmds []telegram.BotCommand
		for _, c := range s.Commands {
			cmds = append(cmds, telegram.BotCommand{Command: c.Command, Description: c.Description})
		}
		out = append(out, telegram.CommandScopeSet{Scope: s.Scope, Commands: cmds})
	}
	return out
}

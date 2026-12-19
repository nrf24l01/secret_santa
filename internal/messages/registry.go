package messages

// requiredTemplateIDs lists template IDs that handlers and the worker
// render; Load rejects a bundle missing any of them.
var requiredTemplateIDs = []string{
	"user.no_game", "registration.invitation", "registration.registered", "registration.closed",
	"user.menu", "game.waiting", "game.finished", "game.assignment",
	"game.deadline_changed", "game.closed", "game.finished_notice", "game.cancelled_notice",
	"wishlist.current", "wishlist.changed", "wishlist.added", "wishlist.removed", "wishlist.resync",
	"chat.compose", "chat.incoming_from_santa", "chat.incoming_from_recipient",
	"chat.status_queued", "chat.status_now", "chat.status_sent", "chat.status_failed", "chat.history",
	"admin.participant_joined", "admin.participant_rejoined", "admin.participant_left",
	"admin.draw_result", "admin.broadcast",
	"superadmin.draw_blocked", "superadmin.feasible", "superadmin.infeasible", "superadmin.search_limit",
	"reminders.registration", "reminders.gift_deadline", "util.date",
}

// registryFixtures returns fixture data used to validate every registered
// template on load, covering both empty and populated optional branches.
func registryFixtures() map[string][]any {
	return map[string][]any{
		"user.no_game": {
			NoGameDTO{},
		},
		"registration.invitation": {
			InvitationDTO{},
			InvitationDTO{
				Title:                "Тайный Санта",
				RegistrationDeadline: 1000000,
				GiftDeadline:         2000000,
				Timezone:             "UTC",
			},
		},
		"registration.registered": {
			RegisteredDTO{},
		},
		"registration.closed": {
			struct{}{},
		},
		"user.menu": {
			UserMenuDTO{},
			UserMenuDTO{
				Title:             "Тайный Санта",
				RecipientName:     "Александр",
				RecipientUsername: "alex",
				GiftDeadline:      1000000,
				Timezone:          "UTC",
				HasRecipient:      true,
			},
		},
		"game.waiting": {
			WaitingDTO{Title: "Тайный Санта"},
		},
		"game.finished": {
			FinishedDTO{Title: "Тайный Санта", Status: "FINISHED"},
			FinishedDTO{Title: "Тайный Санта", Status: "FINISHED", HasAssignment: true, RecipientName: "Александр"},
		},
		"game.assignment": {
			AssignmentDTO{},
			AssignmentDTO{
				RecipientName:     "Александр",
				RecipientUsername: "alex",
				Wishlist:          "Книга",
				HasWishlist:       true,
				GiftDeadline:      1000000,
				Timezone:          "UTC",
			},
		},
		"wishlist.current": {
			WishlistCurrentDTO{},
			WishlistCurrentDTO{Content: "Книга", HasContent: true},
		},
		"wishlist.changed": {
			WishlistChangedDTO{RecipientName: "Александр", Diff: "+ Чай."},
		},
		"wishlist.added": {
			WishlistAddedDTO{RecipientName: "Александр", Wishes: "Книга"},
		},
		"wishlist.removed": {
			WishlistRemovedDTO{RecipientName: "Александр"},
		},
		"wishlist.resync": {
			WishlistResyncDTO{RecipientName: "Александр", Wishes: "Книга"},
		},
		"admin.participant_joined": {
			AdminParticipantDTO{},
			AdminParticipantDTO{Name: "Александр", Username: "alex", Count: 17},
		},
		"admin.participant_rejoined": {
			AdminParticipantDTO{Name: "Александр", Count: 17},
		},
		"admin.participant_left": {
			AdminParticipantDTO{Name: "Александр", Count: 16},
		},
		"superadmin.draw_blocked": {
			struct{}{},
		},
		"superadmin.feasible":     {struct{}{}},
		"superadmin.infeasible":   {struct{}{}},
		"superadmin.search_limit": {struct{}{}},
		"util.date": {
			DateDTO{},
			DateDTO{Ts: 1000000, Tz: "UTC"},
		},
		"admin.broadcast": {
			BroadcastDTO{},
			BroadcastDTO{Text: "Встреча."},
		},
		"admin.draw_result": {
			DrawStatsDTO{},
			DrawStatsDTO{Count: 24, Wishes: 18, Queued: 24},
		},
		"chat.compose": {
			ChatComposeDTO{RecipientName: "Александр"},
			ChatComposeDTO{RecipientName: "Александр", ToSanta: true},
		},
		"chat.incoming_from_santa": {
			ChatIncomingDTO{},
			ChatIncomingDTO{Text: "Какой размер?", SenderName: "Александр"},
			ChatIncomingDTO{Text: "Смотри", SenderName: "Александр", PhotoFileID: "AgACAgIAAx"},
		},
		"chat.incoming_from_recipient": {
			ChatIncomingDTO{},
			ChatIncomingDTO{Text: "Обычно L", SenderName: "Александр"},
			ChatIncomingDTO{Text: "", SenderName: "Александр", PhotoFileID: "AgACAgIAAx"},
		},
		"chat.history": {
			ChatHistoryDTO{},
			ChatHistoryDTO{Messages: []ChatHistoryItem{{Direction: "to", Text: "Привет"}, {Direction: "from", Text: "", Photo: true}}},
		},
		"chat.status_now": {ChatStatusDTO{}},
		"chat.status_queued": {
			ChatStatusDTO{},
			ChatStatusDTO{Text: "Привет", Minutes: 25, HasMinutes: true, HasPhoto: true, ReplyToText: "вопрос", HasReplyTo: true},
		},
		"chat.status_sent":   {ChatStatusDTO{Text: "Привет"}},
		"chat.status_failed": {ChatStatusDTO{Text: "Привет", HasPhoto: true}},
		"game.deadline_changed": {
			DeadlineChangedDTO{},
			DeadlineChangedDTO{OldDeadline: 1000000, NewDeadline: 2000000, Timezone: "UTC"},
		},
		"reminders.registration": {
			RegistrationReminderDTO{},
			RegistrationReminderDTO{Deadline: 1000000, Timezone: "UTC"},
		},
		"reminders.gift_deadline": {
			GiftReminderDTO{},
			GiftReminderDTO{RecipientName: "Александр", Deadline: 1000000, Timezone: "UTC"},
		},
		"game.closed": {
			GameClosedDTO{Title: "Тайный Санта"},
		},
		"game.finished_notice": {
			GameFinishedDTO{Title: "Тайный Санта"},
		},
		"game.cancelled_notice": {
			GameCancelledDTO{Title: "Тайный Санта"},
		},
	}
}

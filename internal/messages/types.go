package messages

// DTOs passed to templates. All fields are primitive values; no services,
// repositories, or clients are exposed to templates.

// NoGameDTO is the "no current game" screen.
type NoGameDTO struct{}

// InvitationDTO is the pre-registration invitation screen.
type InvitationDTO struct {
	Title                string
	RegistrationDeadline int64 // epoch millis, 0 if unset
	GiftDeadline         int64
	Budget               string
	Timezone             string
}

// RegisteredDTO confirms registration and prompts for wishes.
type RegisteredDTO struct{}

// UserMenuDTO is the participant main menu.
type UserMenuDTO struct {
	Title             string
	RecipientName     string
	RecipientUsername string
	GiftDeadline      int64
	Budget            string
	GiftReady         bool
	HasRecipient      bool
	Timezone          string
}

// WaitingDTO is shown between registration closure and the draw.
type WaitingDTO struct {
	Title string
}

// FinishedDTO is shown in terminal states.
type FinishedDTO struct {
	Title         string
	Status        string
	HasAssignment bool
	RecipientName string
}

// AssignmentDTO is the initial assignment notification.
type AssignmentDTO struct {
	RecipientName     string
	RecipientUsername string
	Wishlist          string
	HasWishlist       bool
	GiftDeadline      int64
	Timezone          string
}

// WishlistCurrentDTO shows the user's own wishes.
type WishlistCurrentDTO struct {
	Content                 string
	HasContent              bool
	Editing, Saved, Invalid bool
}

// WishlistChangedDTO notifies the giver about a wish diff.
type WishlistChangedDTO struct {
	RecipientName string
	Diff          string
}

// WishlistAddedDTO notifies the giver about newly added wishes.
type WishlistAddedDTO struct {
	RecipientName string
	Wishes        string
}

// WishlistRemovedDTO notifies the giver that wishes were removed.
type WishlistRemovedDTO struct {
	RecipientName string
}

// WishlistResyncDTO delivers the full latest wishlist after a failure.
type WishlistResyncDTO struct {
	RecipientName string
	Wishes        string
}

// ChatComposeDTO prompts for an outgoing anonymous message. ReplyToText
// quotes the message being answered (reply flow).
type ChatComposeDTO struct {
	RecipientName string
	ToSanta       bool
	ReplyToText   string
	HasReplyTo    bool
}

// ChatHistoryDTO renders the conversation history.
type ChatHistoryDTO struct {
	Messages []ChatHistoryItem
}

// ChatHistoryItem is one rendered history entry.
type ChatHistoryItem struct {
	Direction string // "to" or "from"
	Text      string
	Photo     bool
}

// ChatStatusDTO is the sender's editable status line. It echoes the
// outgoing message text, marks an attached image, and names the question
// being answered (for replies).
type ChatStatusDTO struct {
	Text        string
	HasPhoto    bool
	ReplyToText string
	HasReplyTo  bool
	Minutes     int // upper bound of the send window; 0 = sending now
	HasMinutes  bool
}

// ChatIncomingDTO renders an incoming anonymous message. The sender DTO
// carries the display name only — never IDs, usernames, or links.
// PhotoFileID is non-empty when the message carries an image; the renderer
// uses the trusted photoTemplate instead of embedding the ID in text.
type ChatIncomingDTO struct {
	Text        string
	SenderName  string
	PhotoFileID string
}

// DeadlineChangedDTO shows old and new deadlines.
type DeadlineChangedDTO struct {
	OldDeadline int64
	NewDeadline int64
	Timezone    string
}

// RegistrationReminderDTO reminds to register.
type RegistrationReminderDTO struct {
	Deadline int64
	Timezone string
}

// GiftReminderDTO reminds about the gift.
type GiftReminderDTO struct {
	RecipientName string
	Deadline      int64
	Timezone      string
}

// GameClosedDTO announces registration closure.
type GameClosedDTO struct {
	Title string
}

// GameFinishedDTO announces game completion.
type GameFinishedDTO struct {
	Title string
}

// AdminParticipantDTO is the admin notification about membership change.
type AdminParticipantDTO struct {
	Name     string
	Username string
	Count    int
}

// BroadcastDTO is the announcement payload.
type BroadcastDTO struct {
	Text string
}

// DateDTO is the payload for the date utility template.
type DateDTO struct {
	Ts int64
	Tz string
}

// DrawStatsDTO is the admin draw summary.
type DrawStatsDTO struct {
	Count  int
	Wishes int
	Queued int
}

// GameCancelledDTO announces cancellation.
type GameCancelledDTO struct {
	Title string
}

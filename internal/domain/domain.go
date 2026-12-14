// Package domain holds core domain types.
package domain

// GameStatus is the game lifecycle state.
type GameStatus string

// Game states (spec section 5).
const (
	StatusDraft        GameStatus = "DRAFT"
	StatusRegistration GameStatus = "REGISTRATION"
	StatusWaiting      GameStatus = "WAITING"
	StatusActive       GameStatus = "ACTIVE"
	StatusFinished     GameStatus = "FINISHED"
	StatusCancelled    GameStatus = "CANCELLED"
)

// Terminal reports whether the state is final.
func (s GameStatus) Terminal() bool {
	return s == StatusFinished || s == StatusCancelled
}

// NonTerminal reports whether the state is still mutable.
func (s GameStatus) NonTerminal() bool {
	return !s.Terminal()
}

// ParticipantStatus is membership state.
type ParticipantStatus string

// Participant states (spec section 13).
const (
	PartRegistered ParticipantStatus = "REGISTERED"
	PartWithdrawn  ParticipantStatus = "WITHDRAWN"
	PartExcluded   ParticipantStatus = "EXCLUDED"
)

// RuleDirection is an assignment restriction direction.
type RuleDirection string

// Rule directions.
const (
	DirectionIncoming RuleDirection = "INCOMING"
	DirectionOutgoing RuleDirection = "OUTGOING"
)

// RuleMode is a restriction mode.
type RuleMode string

// Rule modes.
const (
	ModeUnrestricted RuleMode = "UNRESTRICTED"
	ModeAllowlist    RuleMode = "ALLOWLIST"
)

// Game is a game row.
type Game struct {
	ID                          int64
	Title                       string
	Status                      GameStatus
	Timezone                    string
	RegistrationDeadline        int64
	GiftDeadline                int64
	Budget                      string
	Rules                       string
	RegistrationScheduleVersion int64
	GiftScheduleVersion         int64
	ConstraintVersion           int64
	RosterVersion               int64
	SettingsVersion             int64
	CreatedBy                   int64
	CreatedAt                   int64
	UpdatedAt                   int64
	StartedAt                   int64
	FinishedAt                  int64
}

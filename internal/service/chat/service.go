// Package chat implements anonymous two-channel messaging.
package chat

import (
	"context"
	cryptorand "crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"santa/internal/clock"
	"santa/internal/domain"
	"santa/internal/logx"
	"santa/internal/repository"
	"santa/internal/telegram"
	"santa/internal/worker"
)

// MaxLength is the message size limit in Unicode code points.
const MaxLength = 2000

// RateLimit is the accepted outgoing message cap per rolling window.
const RateLimit = 10

// RateWindow is the rolling rate-limit window.
const RateWindow = 60 * time.Second

var ErrRateLimit = errors.New("chat: rate limit reached, try again later")

// Send delay bounds (default 15–30 min): a randomized delay decouples the
// sender's "online now" from the recipient's notification time, preventing
// timing-based deanonymization (spec section 9.2 spirit).
const (
	MinSendDelay = 15 * time.Minute
	MaxSendDelay = 30 * time.Minute
)

// Side selects a conversation channel for history.
type Side string

// Conversation sides.
const (
	SideFromSanta   Side = "from_santa"   // incoming channel (participant is receiver)
	SideToRecipient Side = "to_recipient" // outgoing channel (participant is giver)
)

// Target selects which anonymous channel a fresh message goes to.
type Target int

// Channel targets.
const (
	TargetRecipient Target = iota // to the assigned recipient
	TargetSanta                   // to the participant's own giver
)

// HistoryItem is one rendered history entry.
type HistoryItem struct {
	Direction             string // "to" or "from"
	Text                  string
	PhotoFileID           string // non-empty marks a photo message
	ID                    int64
	ReplyText             string
	State                 string
	NotificationID, DueAt int64
	Attempts              int
}

// Service owns anonymous messaging.
type Service struct {
	db  *sql.DB
	clk clock.Clock
	log *slog.Logger
	// randIntn returns a non-negative random number < n; injectable for
	// deterministic tests.
	randIntn func(n int) int
}

// NewService builds the chat service with crypto/rand-backed randomness.
func NewService(d *sql.DB, clk clock.Clock, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: d, clk: clk, log: log, randIntn: defaultRandIntn}
}

// SetDelayRandomizer overrides the random source (tests).
func (s *Service) SetDelayRandomizer(fn func(n int) int) { s.randIntn = fn }

// defaultRandIntn is the production random source.
func defaultRandIntn(n int) int {
	big, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(big.Int64())
}

// sendDelay draws a randomized delay in [MinSendDelay, MaxSendDelay).
func (s *Service) sendDelay() time.Duration {
	span := int((MaxSendDelay - MinSendDelay) / time.Millisecond)
	return MinSendDelay + time.Duration(s.randIntn(span))*time.Millisecond
}

// Send routes one anonymous message through the sender's assignment.
// replyTo may be nil (fresh message) or an internal message ID the actor
// received in the same conversation. photoFileID is an optional Telegram
// file ID of the image to attach (empty = text-only message).
func (s *Service) Send(ctx context.Context, tx repository.DBTX, senderParticipantID int64, text string, target Target, photoFileID string, statusMsgRef int64, replyTo *int64) (int64, int64, error) {
	if len([]rune(text)) > MaxLength {
		return 0, 0, fmt.Errorf("chat: message exceeds %d characters", MaxLength)
	}
	if strings.TrimSpace(text) == "" && photoFileID == "" {
		return 0, 0, fmt.Errorf("chat: message must not be empty")
	}
	// Rate limit across both channels, atomically (indexed timestamp scan).
	windowStart := s.clk.Now().Add(-RateWindow).UnixMilli()
	var sent int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM chat_messages
		WHERE sender_participant_id=? AND created_at > ?`, senderParticipantID, windowStart).Scan(&sent); err != nil {
		return 0, 0, fmt.Errorf("chat: rate check: %w", err)
	}
	if sent >= RateLimit {
		// Actor-only metadata: no counterpart information (spec section 16.2).
		var rateActor int64
		_ = tx.QueryRowContext(ctx, `SELECT u.telegram_id FROM participants p JOIN users u ON u.id=p.user_id WHERE p.id=?`, senderParticipantID).Scan(&rateActor)
		s.log.Warn("chat.rate_limited", logx.Event("chat.rate_limited"), logx.Component("chat"), slog.Int64("actor", rateActor))
		return 0, 0, ErrRateLimit
	}
	// Resolve the conversation and counterpart from the assignment.
	var assignmentID, counterpartID int64
	if replyTo != nil {
		// The actor must have been the stored recipient of that message.
		err := tx.QueryRowContext(ctx, `
			SELECT m.assignment_id, m.sender_participant_id
			FROM chat_messages m
			JOIN assignments a ON a.id = m.assignment_id
			JOIN games g ON g.id = a.game_id
			WHERE m.id=? AND m.recipient_participant_id=? AND m.delivery_state='SENT' AND g.status='ACTIVE'`,
			*replyTo, senderParticipantID).Scan(&assignmentID, &counterpartID)
		if err != nil {
			return 0, 0, fmt.Errorf("chat: reply reference is not available to you")
		}
	} else {
		var q string
		if target == TargetSanta {
			// To the participant's own Santa: the incoming channel, where
			// the participant is the receiver.
			q = `SELECT id, giver_id FROM assignments
				WHERE receiver_id=? AND game_id IN (SELECT id FROM games WHERE status='ACTIVE')`
		} else {
			// To the assigned recipient (outgoing channel).
			q = `SELECT id, receiver_id FROM assignments
				WHERE giver_id=? AND game_id IN (SELECT id FROM games WHERE status='ACTIVE')`
		}
		err := tx.QueryRowContext(ctx, q, senderParticipantID).Scan(&assignmentID, &counterpartID)
		if err != nil {
			return 0, 0, fmt.Errorf("chat: no active assignment")
		}
	}
	// The game must still be active and before the gift deadline.
	var status string
	var giftDeadline, gameID int64
	if err := tx.QueryRowContext(ctx, `
		SELECT g.status, COALESCE(g.gift_deadline,0), g.id FROM assignments a JOIN games g ON g.id=a.game_id WHERE a.id=?`,
		assignmentID).Scan(&status, &giftDeadline, &gameID); err != nil {
		return 0, 0, fmt.Errorf("chat: assignment: %w", err)
	}
	if domain.GameStatus(status) != domain.StatusActive {
		return 0, 0, fmt.Errorf("chat: messaging is only available in an active game")
	}
	if giftDeadline != 0 && s.clk.Now().UnixMilli() >= giftDeadline {
		return 0, 0, fmt.Errorf("chat: the gift deadline has passed")
	}
	// Endpoints must be distinct participants of the same assignment.
	if counterpartID == senderParticipantID {
		return 0, 0, fmt.Errorf("chat: invalid conversation")
	}
	var n int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM assignments WHERE id=? AND ((giver_id=? AND receiver_id=?) OR (giver_id=? AND receiver_id=?))`,
		assignmentID, senderParticipantID, counterpartID, counterpartID, senderParticipantID).Scan(&n); err != nil || n == 0 {
		return 0, 0, fmt.Errorf("chat: conversation endpoints mismatch")
	}
	// Resolved original text for replies (echoed in the sender's status
	// line: "we are answering this question").
	replyText := ""
	if replyTo != nil {
		var hasPhoto string
		if err := tx.QueryRowContext(ctx, `SELECT content, COALESCE(photo_file_id,'') FROM chat_messages WHERE id=?`, *replyTo).Scan(&replyText, &hasPhoto); err != nil {
			return 0, 0, fmt.Errorf("chat: reply reference is not available to you")
		}
		if hasPhoto != "" {
			replyText = strings.TrimSpace(replyText)
			if replyText == "" {
				replyText = "[изображение]"
			}
		}
	}

	// Persist message and delivery event atomically.
	now := s.clk.Now().UnixMilli()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO chat_messages (assignment_id, sender_participant_id, recipient_participant_id, reply_to_id, content, photo_file_id, created_at, delivery_state)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'PENDING')`,
		assignmentID, senderParticipantID, counterpartID, replyTo, text, photoFileID, now)
	if err != nil {
		return 0, 0, fmt.Errorf("chat: save: %w", err)
	}
	msgID, _ := res.LastInsertId()
	// Sender DTO carries the display name only.
	var senderName string
	var senderTG int64
	_ = tx.QueryRowContext(ctx, `
		SELECT u.display_name, u.telegram_id FROM participants p JOIN users u ON u.id=p.user_id WHERE p.id=?`,
		senderParticipantID).Scan(&senderName, &senderTG)
	// The sender is the counterpart's santa when the sender gives to the
	// counterpart.
	var giverOfCounterpart int64
	_ = tx.QueryRowContext(ctx, `SELECT giver_id FROM assignments WHERE id=?`, assignmentID).Scan(&giverOfCounterpart)
	// The sender is the counterpart's Santa when the sender gives to the
	// counterpart; in that direction the DTO must not contain the sender
	// name (spec section 9.2). In the other direction the display name is
	// the only identifying field.
	templateID := "chat.incoming_from_recipient"
	payload := map[string]any{"Text": text, "SenderName": senderName, "PhotoFileID": photoFileID}
	if giverOfCounterpart == senderParticipantID {
		templateID = "chat.incoming_from_santa"
		payload = map[string]any{"Text": text, "PhotoFileID": photoFileID}
	}
	if replyTo != nil {
		payload["ReplyToText"] = replyText
	}
	var counterpartChat int64
	if err := tx.QueryRowContext(ctx, `
		SELECT u.telegram_id FROM participants p JOIN users u ON u.id=p.user_id WHERE p.id=?`,
		counterpartID).Scan(&counterpartChat); err != nil {
		return 0, 0, fmt.Errorf("chat: counterpart: %w", err)
	}
	payloadJSON, _ := json.Marshal(payload)
	streamKey := fmt.Sprintf("chat_%d", assignmentID)
	var maxSeq sql.NullInt64
	_ = tx.QueryRowContext(ctx, `SELECT MAX(sequence) FROM notifications WHERE stream_key=?`, streamKey).Scan(&maxSeq)
	kb := worker.KB([]telegram.Button{{Text: "Ответить", Data: fmt.Sprintf("chat:reply:%d", msgID)}})
	// Randomized send delay decouples the sender's online time from the
	// recipient's notification time (anti-deanonymization).
	delay := s.sendDelay()
	nextAttempt := s.clk.Now().Add(delay).UnixMilli()
	notifID, err := worker.Enqueue(ctx, tx, worker.Notification{
		GameID:          gameID,
		TelegramChatID:  counterpartChat,
		Type:            "CHAT",
		TemplateID:      templateID,
		Payload:         payloadJSON,
		Idempotency:     fmt.Sprintf("chat_%d_%d", assignmentID, msgID),
		StreamKey:       streamKey,
		Sequence:        maxSeq.Int64 + 1,
		ReplyRef:        msgID,
		Keyboard:        kb,
		PhotoFileID:     photoFileID,
		NextAttemptAtMs: nextAttempt,
		StatusMsgID:     statusMsgRef,
	})
	if err != nil {
		return 0, 0, fmt.Errorf("chat: enqueue: %w", err)
	}
	s.log.Debug("chat.queued", logx.Event("chat.queued"), logx.Component("chat"),
		slog.Int64("actor", senderTG), slog.Int64("delay_ms", delay.Milliseconds()))
	return msgID, notifID, nil
}

// History orders each side by when messages became visible to that participant:
// creation for outgoing messages, delivery for incoming (delays can reorder them).
func (s *Service) History(ctx context.Context, tx repository.DBTX, participantID int64, side Side) ([]HistoryItem, error) {
	query := `
		SELECT m.id, m.content, m.sender_participant_id, COALESCE(m.photo_file_id,''),
			COALESCE(NULLIF(q.content,''), CASE WHEN q.photo_file_id<>'' THEN 'Фото' ELSE '' END),
			CASE WHEN m.delivery_state='SENT' THEN 'SENT' ELSE COALESCE(n.status,m.delivery_state) END,
			COALESCE(n.id,0), COALESCE(n.next_attempt_at,0), COALESCE(n.attempts,0)
		FROM chat_messages m
		JOIN assignments a ON a.id = m.assignment_id
		JOIN games g ON g.id = a.game_id
		LEFT JOIN chat_messages q ON q.id=m.reply_to_id AND q.assignment_id=a.id AND q.delivery_state='SENT'
		LEFT JOIN notifications n ON n.idempotency_key='chat_'||a.id||'_'||m.id AND n.type='CHAT'
		WHERE g.status IN ('ACTIVE','FINISHED') AND %s
			AND (m.sender_participant_id=? OR (m.recipient_participant_id=? AND m.delivery_state='SENT'))
		ORDER BY CASE WHEN m.sender_participant_id=? THEN m.created_at ELSE COALESCE(m.delivered_at,m.created_at) END,
			CASE WHEN m.recipient_participant_id=? THEN n.telegram_message_id END, m.id`
	var cond string
	switch side {
	case SideFromSanta:
		cond = "a.receiver_id = ?"
	case SideToRecipient:
		cond = "a.giver_id = ?"
	default:
		return nil, fmt.Errorf("chat: unknown conversation side")
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(query, cond), participantID, participantID, participantID, participantID, participantID)
	if err != nil {
		return nil, fmt.Errorf("chat: history: %w", err)
	}
	defer rows.Close()
	var out []HistoryItem
	for rows.Next() {
		var h HistoryItem
		var senderID int64
		if err := rows.Scan(&h.ID, &h.Text, &senderID, &h.PhotoFileID, &h.ReplyText, &h.State, &h.NotificationID, &h.DueAt, &h.Attempts); err != nil {
			return nil, err
		}
		if senderID == participantID {
			h.Direction = "to"
		} else {
			h.Direction = "from"
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// MarkDelivered records delivery state of one message.
func (s *Service) MarkDelivered(ctx context.Context, q repository.DBTX, messageID int64, ok bool) error {
	state := "SENT"
	if !ok {
		state = "FAILED"
	}
	_, err := q.ExecContext(ctx, `UPDATE chat_messages SET delivery_state=?, delivered_at=? WHERE id=?`, state, s.clk.Now().UnixMilli(), messageID)
	return err
}

package handlers

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"santa/internal/domain"
	"santa/internal/messages"
	"santa/internal/repository"
	"santa/internal/service/chat"
	"santa/internal/session"
	"santa/internal/telegram"
)

func (h *Hub) chatParticipant(ctx context.Context, tx repository.DBTX, userID int64) (domain.Game, participant, bool) {
	g, err := h.currentGame(ctx, tx)
	if err != nil || g.Status != domain.StatusActive || (g.GiftDeadline != 0 && g.GiftDeadline <= h.clk.Now().UnixMilli()) {
		return g, participant{}, false
	}
	p, found := h.participant(ctx, tx, userID, g.ID)
	return g, p, found && p.status == domain.PartRegistered
}

func (h *Hub) showHistory(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	if _, _, ok := h.chatParticipant(ctx, tx, userID); !ok {
		return h.showMenu(ctx, tx, env, userID)
	}
	return h.Render(ctx, env.ChatID, "chat.history", messages.ChatHistoryDTO{Picker: true}, replyKeyboard(h.bundle.Get(), "chat_santa", "chat_recipient", "back"))
}

func (h *Hub) startChatCompose(ctx context.Context, tx repository.DBTX, env Envelope, userID int64, toSanta bool) error {
	g, p, ok := h.chatParticipant(ctx, tx, userID)
	if !ok || (toSanta && p.giverID == 0) || (!toSanta && p.recipientID == 0) {
		return h.showMenu(ctx, tx, env, userID)
	}
	side := chat.SideToRecipient
	if toSanta {
		side = chat.SideFromSanta
	}
	return h.openThread(env, userID, g, p, panelView{side: side, writing: true})
}

// Resolve the side from the stored assignment, never from the button's label.
func replySide(ctx context.Context, tx repository.DBTX, pid, id int64) (chat.Side, error) {
	var giver int64
	err := tx.QueryRowContext(ctx, `SELECT a.giver_id FROM chat_messages m JOIN assignments a ON a.id=m.assignment_id
		WHERE m.id=? AND m.recipient_participant_id=? AND m.delivery_state='SENT'`, id, pid).Scan(&giver)
	if err != nil {
		return "", err
	}
	if giver == pid {
		return chat.SideToRecipient, nil
	}
	return chat.SideFromSanta, nil
}

func (h *Hub) chatAction(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, p, ok := h.chatParticipant(ctx, tx, userID)
	if !ok || env.ChatID != env.From.ID {
		return h.showMenu(ctx, tx, env, userID)
	}
	parts := strings.Split(env.CallbackData, ":")
	if len(parts) < 3 {
		return nil
	}
	id, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if err != nil || id < 0 {
		return nil
	}
	var v panelView
	switch parts[1] {
	case "page":
		if len(parts) != 4 {
			return nil
		}
		v.side = chat.Side(parts[2])
		if v.side != chat.SideFromSanta && v.side != chat.SideToRecipient {
			return nil
		}
		v.page = int(id)
		// Pagination is still the same conversation. Only resume a live
		// draft from that exact panel; never arm an old button's addressee.
		var draft bool
		err = tx.QueryRowContext(ctx, `SELECT b.writing,b.reply_id FROM participant_panels b
			JOIN user_sessions s ON s.user_id=? AND s.game_id=? AND s.expires_at>?
			WHERE b.chat_id=? AND b.message_id=? AND b.participant_id=? AND b.side=?
			  AND s.state IN (?,?,?)`, userID, g.ID, h.clk.Now().UnixMilli(), env.ChatID, env.CallbackMsgID, p.id, v.side,
			sessionAwaitingChatSanta, sessionAwaitingChatRecipient, sessionAwaitingChatReply).Scan(&draft, &v.replyID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		err = session.ClearTxf(ctx, tx, userID)
		v.writing = draft
	case "reply":
		v.side, err = replySide(ctx, tx, p.id, id)
		v.replyID, v.writing = id, true
	case "sendnow", "delay", "earlier", "focus":
		v, err = h.scheduleChat(ctx, tx, g, p.id, id, parts[1])
	default:
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return h.showHistory(ctx, tx, env, userID)
	}
	if err != nil {
		return err
	}
	return h.openThread(env, userID, g, p, v)
}

// Keep unaccepted input in Telegram and make it clear that nothing was sent.
func (h *Hub) expiredChat(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	var v panelView
	err := tx.QueryRowContext(ctx, `SELECT participant_id,side FROM participant_panels WHERE chat_id=? AND side<>''`, env.ChatID).Scan(&v.participantID, &v.side)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, p, ok := h.chatParticipant(ctx, tx, userID); !ok || p.id != v.participantID {
		return nil
	}
	v.issue = "expired"
	h.pending = append(h.pending, Outbound{ChatID: env.ChatID, panel: &v, moveDown: true})
	return nil
}

// The notification's chat ID belongs to the recipient. Authorization follows
// the message back to its sender, including for buttons issued before upgrade.
func (h *Hub) scheduleChat(ctx context.Context, tx repository.DBTX, g domain.Game, pid, id int64, action string) (panelView, error) {
	var giver, at int64
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT a.giver_id,COALESCE(n.next_attempt_at,0),
		n.status='PENDING' AND n.attempts=0 AND m.delivery_state='PENDING'
		FROM notifications n JOIN chat_messages m ON m.id=n.reply_ref JOIN assignments a ON a.id=m.assignment_id
		WHERE n.id=? AND n.type='CHAT' AND n.game_id=a.game_id AND a.game_id=? AND m.sender_participant_id=?`,
		id, g.ID, pid).Scan(&giver, &at, &pending)
	if err != nil {
		return panelView{}, err
	}
	v := panelView{side: chat.SideFromSanta, focus: id}
	if giver == pid {
		v.side = chat.SideToRecipient
	}
	if !pending || action == "focus" {
		return v, nil
	}
	now := h.clk.Now().UnixMilli()
	switch action {
	case "sendnow":
		at = now
	case "delay":
		at = max(now, at) + time.Hour.Milliseconds()
	case "earlier":
		at = max(now, at-time.Hour.Milliseconds())
	}
	if g.GiftDeadline != 0 && at >= g.GiftDeadline {
		v.issue = "deadline"
		return v, nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE notifications SET next_attempt_at=?,updated_at=? WHERE id=? AND status='PENDING' AND attempts=0`, at, now, id)
	return v, err
}

func (h *Hub) openThread(env Envelope, userID int64, g domain.Game, p participant, v panelView) error {
	v.participantID = p.id
	o := Outbound{ChatID: env.ChatID, EditOf: env.CallbackMsgID, panel: &v}
	if v.writing {
		o.prompt = &session.Session{UserID: userID, GameID: g.ID, State: v.chatState()}
	}
	h.pending = append(h.pending, o)
	return nil
}

func (h *Hub) sendChat(ctx context.Context, tx repository.DBTX, env Envelope, sess session.Session) error {
	g, p, ok := h.chatParticipant(ctx, tx, sess.UserID)
	if !ok || (sess.GameID != 0 && sess.GameID != g.ID) {
		_ = session.ClearTxf(ctx, tx, sess.UserID)
		return h.showMenu(ctx, tx, env, sess.UserID)
	}
	replyID, prompt, _ := parseChatSessionPayload(sess.Payload)
	var reply *int64
	v := panelView{participantID: p.id, side: chat.SideToRecipient}
	if sess.State == sessionAwaitingChatReply {
		side, err := replySide(ctx, tx, p.id, replyID)
		if errors.Is(err, sql.ErrNoRows) {
			_ = session.ClearTxf(ctx, tx, sess.UserID)
			return h.showHistory(ctx, tx, env, sess.UserID)
		}
		if err != nil {
			return err
		}
		v.side = side
		reply = &replyID
	} else if sess.State == sessionAwaitingChatSanta {
		v.side = chat.SideFromSanta
	}
	// Pre-upgrade sessions have no panel row. Once a panel exists the
	// visible participant, destination and quoted message must all match.
	var matches bool
	err := tx.QueryRowContext(ctx, `SELECT writing AND participant_id=? AND side=? AND reply_id=? AND message_id=?
		FROM participant_panels WHERE chat_id=?`, p.id, v.side, replyID, prompt, env.ChatID).Scan(&matches)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && !matches {
		if err := session.ClearTxf(ctx, tx, sess.UserID); err != nil {
			return err
		}
		return h.expiredChat(ctx, tx, env, sess.UserID)
	}
	target := chat.TargetRecipient
	if v.side == chat.SideFromSanta {
		target = chat.TargetSanta
	}
	text := env.Text
	if env.PhotoFileID != "" && env.Caption != "" {
		text = env.Caption
	}
	o := Outbound{ChatID: env.ChatID, EditOf: prompt, panel: &v}
	switch {
	case utf8.RuneCountInString(text) > chat.MaxLength:
		v.issue = "length"
	case strings.TrimSpace(text) == "" && env.PhotoFileID == "":
		v.issue = "empty"
	default:
		_, notif, err := h.chatSvc.Send(ctx, tx, p.id, text, target, env.PhotoFileID, prompt, reply)
		if errors.Is(err, chat.ErrRateLimit) {
			v.issue = "rate"
		} else if err != nil {
			return err // roll back both message and delivery event
		} else {
			v.focus = notif
			if err := session.ClearTxf(ctx, tx, sess.UserID); err != nil {
				return err
			}
			if env.PhotoFileID != "" {
				// The panel only shows a marker. Keep the original above it.
				o.moveDown = true
			} else {
				o.cleanupID = env.MessageID
			}
		}
	}
	if v.issue != "" {
		v.writing = true
		v.replyID = replyID
		o.prompt = &sess
	}
	h.pending = append(h.pending, o)
	return nil
}

func threadKeyboard(b *messages.Bundle, v panelView, page, pages int, selected chat.HistoryItem, next, now, deadline int64) telegram.InlineKeyboard {
	var kb telegram.InlineKeyboard
	add := func(key, data string) { kb = append(kb, []telegram.Button{{Text: b.Button(key), Data: data}}) }
	pageKey := "chat:page:" + string(v.side) + ":"
	if page+1 < pages {
		add("chat_older", pageKey+strconv.Itoa(page+1))
	}
	if page > 0 {
		add("chat_newer", pageKey+strconv.Itoa(page-1))
		if page > 1 {
			add("chat_latest", pageKey+"0")
		}
	} else {
		if selected.State == "PENDING" && selected.Attempts == 0 && selected.NotificationID != 0 && selected.DueAt > now {
			id := itoa(selected.NotificationID)
			add("chat_sendnow", "chat:sendnow:"+id)
			if deadline == 0 || selected.DueAt+time.Hour.Milliseconds() < deadline {
				add("chat_delay", "chat:delay:"+id)
			}
			if selected.DueAt-now > time.Hour.Milliseconds() {
				add("chat_earlier", "chat:earlier:"+id)
			}
		}
		if next != 0 {
			add("chat_next", "chat:focus:"+itoa(next))
		}
		if !v.writing {
			data := "chat:to_recipient"
			if v.side == chat.SideFromSanta {
				data = "chat:to_santa"
			}
			add("chat_more", data)
		}
	}
	add("back", "btn:back")
	return kb
}

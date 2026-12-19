package handlers

import (
	"context"
	"time"
)

// ChatDelivered is called only after a terminal delivery outcome.
func (h *Hub) ChatDelivered(ctx context.Context, id int64, ok bool) {
	h.panelMu.Lock()
	defer h.panelMu.Unlock()
	if ok {
		h.promoteIncoming(ctx, id)
	}
	v := &panelView{}
	o := Outbound{panel: v}
	// A panel can be reused for a menu or another thread before delivery.
	// Match its current owner and assignment, not a stale Telegram ID.
	err := h.db.QueryRowContext(ctx, `SELECT b.chat_id,b.message_id,b.participant_id,b.side,b.focus,b.writing,b.reply_id,b.page
		FROM chat_messages m JOIN assignments a ON a.id=m.assignment_id
		JOIN participants p ON p.id=m.sender_participant_id JOIN users u ON u.id=p.user_id
		JOIN participant_panels b ON b.chat_id=u.telegram_id AND b.participant_id=p.id
		WHERE m.id=? AND b.side=CASE WHEN a.giver_id=p.id THEN 'to_recipient' ELSE 'from_santa' END`,
		id).Scan(&o.ChatID, &o.EditOf, &v.participantID, &v.side, &v.focus, &v.writing, &v.replyID, &v.page)
	if err != nil || h.renderThread(ctx, &o) != nil {
		return
	}
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := h.sender.EditMessage(c, o.ChatID, o.EditOf, o.HTML, o.KB); err != nil {
		h.log.Debug("chat.panel_refresh_skipped")
	}
}

// Keep Telegram's new-message notification, then turn that very message into
// the open thread. Leave photos, other conversations and older pages alone.
func (h *Hub) promoteIncoming(ctx context.Context, id int64) {
	v := &panelView{}
	o := Outbound{panel: v}
	var previous int64
	err := h.db.QueryRowContext(ctx, `SELECT b.chat_id,b.message_id,b.participant_id,b.side,b.writing,b.reply_id,n.telegram_message_id
		FROM chat_messages m JOIN assignments a ON a.id=m.assignment_id
		JOIN participants p ON p.id=m.recipient_participant_id JOIN users u ON u.id=p.user_id
		JOIN participant_panels b ON b.chat_id=u.telegram_id AND b.participant_id=p.id
		JOIN notifications n ON n.reply_ref=m.id AND n.type='CHAT' AND n.telegram_chat_id=b.chat_id
		WHERE m.id=? AND b.page=0 AND COALESCE(m.photo_file_id,'')='' AND n.status='SENT'
		  AND b.side=CASE WHEN a.giver_id=p.id THEN 'to_recipient' ELSE 'from_santa' END`,
		id).Scan(&o.ChatID, &previous, &v.participantID, &v.side, &v.writing, &v.replyID, &o.EditOf)
	if err != nil || o.EditOf <= previous || h.renderThread(ctx, &o) != nil {
		return
	}
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := h.sender.EditMessage(c, o.ChatID, o.EditOf, o.HTML, o.KB); err != nil {
		return
	}
	if err := h.rememberPanel(ctx, o, previous, o.EditOf); err != nil {
		h.log.Debug("chat.panel_move_failed")
	}
}

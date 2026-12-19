package handlers

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"santa/internal/service/chat"
)

// Only an open conversation can be refreshed by a background delivery.
type panelView struct {
	participantID int64
	side          chat.Side
	focus         int64
	page          int
	replyID       int64
	writing       bool
	issue         string
}

type messageDeleter interface {
	DeleteMessage(context.Context, int64, int64) error
}

// flushPanel runs after the update transaction commits. Serialize writes with
// delivery refreshes so a late status cannot replace a newer menu.
func (h *Hub) flushPanel(ctx context.Context, o Outbound) error {
	h.panelMu.Lock()
	defer h.panelMu.Unlock()
	if o.panel.side != "" {
		if err := h.renderThread(ctx, &o); err != nil {
			return err
		}
	}
	var previous, latest int64
	err := h.db.QueryRowContext(ctx, `SELECT message_id FROM participant_panels WHERE chat_id=?`, o.ChatID).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	target := max(previous, o.EditOf)
	if target != 0 {
		// A notification can bury an otherwise editable message. A tapped
		// text notification itself can become the new working message.
		if err := h.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(telegram_message_id),0) FROM notifications WHERE telegram_chat_id=?`, o.ChatID).Scan(&latest); err != nil {
			return err
		}
	}
	if o.moveDown || latest > target {
		target = 0
	}
	if target != 0 {
		if err := h.sender.EditMessage(ctx, o.ChatID, target, o.HTML, o.KB); err != nil {
			target = 0
		}
	}
	if target == 0 {
		target, err = h.sender.SendMessage(ctx, o.ChatID, o.HTML, o.KB)
		if err != nil || target == 0 {
			return err
		}
	}
	return h.rememberPanel(ctx, o, previous, target)
}

func (h *Hub) rememberPanel(ctx context.Context, o Outbound, previous, target int64) error {
	if _, err := h.db.ExecContext(ctx, `INSERT INTO participant_panels(chat_id,message_id,participant_id,side,focus,writing,reply_id,page)
		VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(chat_id) DO UPDATE SET message_id=excluded.message_id,
		participant_id=excluded.participant_id, side=excluded.side, focus=excluded.focus,
		writing=excluded.writing,reply_id=excluded.reply_id,page=excluded.page`,
		o.ChatID, target, o.panel.participantID, o.panel.side, o.panel.focus, o.panel.writing, o.panel.replyID, o.panel.page); err != nil {
		return err
	}
	if o.CapturePromptFor != 0 {
		h.bindPromptToSession(ctx, o.CapturePromptFor, target)
	}
	if deleter, ok := h.sender.(messageDeleter); ok {
		for _, id := range []int64{previous, o.cleanupID} {
			if id > 0 && id != target {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				_ = deleter.DeleteMessage(c, o.ChatID, id)
				cancel()
			}
		}
	}
	return nil
}

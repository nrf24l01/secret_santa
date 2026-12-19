package handlers

import (
	"context"
	"database/sql"
	"errors"
	"unicode/utf8"

	"santa/internal/messages"
	"santa/internal/service/chat"
	"santa/internal/session"
	"santa/internal/telegram"
)

func excerpt(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit-1]) + "…"
}

// Pack complete entries from the end. Reserve space for the heading, quoted
// question, selection and footer. Telegram measures text after HTML parsing.
func historyPages(items []chat.HistoryItem, name string) [][]messages.ChatHistoryItem {
	var pages [][]messages.ChatHistoryItem
	for end := len(items); end > 0; {
		start, used := end, 0
		for start > 0 && end-start < 14 {
			m := items[start-1]
			cost := utf8.RuneCountInString(m.Text) + utf8.RuneCountInString(name) + min(140, utf8.RuneCountInString(m.ReplyText)) + 96
			if used+cost > 3150 && start < end {
				break
			}
			used += cost
			start--
		}
		page := make([]messages.ChatHistoryItem, 0, end-start)
		for _, m := range items[start:end] {
			item := messages.ChatHistoryItem{Direction: m.Direction, Text: m.Text, Photo: m.PhotoFileID != "", ReplyText: excerpt(m.ReplyText, 140)}
			if m.Direction == "to" {
				item.State = m.State
				if item.State == "CANCELLED" {
					item.State = "FAILED"
				}
			}
			page = append(page, item)
		}
		pages = append(pages, page)
		end = start
	}
	if len(pages) == 0 {
		pages = append(pages, nil)
	}
	return pages
}

// Render after commit, under panelMu. In particular, "send now" may already
// have completed by the time the callback's Telegram edit is ready.
func (h *Hub) renderThread(ctx context.Context, o *Outbound) error {
	v := o.panel
	var userID int64
	if err := h.db.QueryRowContext(ctx, `SELECT id FROM users WHERE telegram_id=?`, o.ChatID).Scan(&userID); err != nil {
		return err
	}
	g, p, ok := h.chatParticipant(ctx, h.db, userID)
	if !ok || p.id != v.participantID {
		return sql.ErrNoRows
	}
	if v.writing && o.prompt == nil {
		// A background refresh must not revive an expired or cancelled prompt.
		s, err := h.sessions.GetScoped(ctx, userID, g.ID)
		if err != nil && !errors.Is(err, session.ErrNoSession) {
			return err
		}
		if err != nil || s.State != v.chatState() || s.Payload != v.payload(o.EditOf) {
			v.writing, v.replyID = false, 0
		}
	}
	items, err := h.chatSvc.History(ctx, h.db, p.id, v.side)
	if err != nil {
		return err
	}
	dto := messages.ChatHistoryDTO{ToSanta: v.side == chat.SideFromSanta, Writing: v.writing, Issue: v.issue, Timezone: g.Timezone}
	if !dto.ToSanta {
		dto.RecipientName = excerpt(p.recipientName, 80)
	}
	pages := historyPages(items, dto.RecipientName)
	v.page = min(v.page, len(pages)-1)
	dto.Messages = pages[v.page]
	dto.Page, dto.Pages = len(pages)-v.page, len(pages)
	var selected chat.HistoryItem
	var waiting []chat.HistoryItem
	for _, m := range items {
		if m.Direction == "from" && m.ID == v.replyID {
			dto.ReplyText = excerpt(m.Text, 180)
			if dto.ReplyText == "" {
				dto.ReplyText = "Фото"
			}
		}
		if m.Direction != "to" || m.NotificationID == 0 {
			continue
		}
		if m.State == "PENDING" && m.Attempts == 0 {
			waiting = append(waiting, m)
		}
		if m.NotificationID == v.focus {
			selected = m
		}
	}
	if selected.ID == 0 && len(waiting) > 0 {
		selected = waiting[len(waiting)-1]
	}
	var next int64
	if len(waiting) > 0 {
		for i, m := range waiting {
			if m.ID == selected.ID {
				next = waiting[(i+1)%len(waiting)].NotificationID
				break
			}
		}
		if next == 0 {
			next = waiting[0].NotificationID
		}
		if next == selected.NotificationID {
			next = 0
		}
	}
	now := h.clk.Now().UnixMilli()
	if v.page == 0 && selected.ID != 0 {
		dto.Status, dto.DueAt = selected.State, selected.DueAt
		if selected.State == "PENDING" {
			if selected.Attempts > 0 {
				dto.Status = "RETRY"
			} else if selected.DueAt <= now {
				dto.Status = "PROCESSING"
			}
		}
		if selected.State == "CANCELLED" {
			dto.Status = "FAILED"
		}
		if selected.ID != items[len(items)-1].ID || len(waiting) > 1 {
			dto.FocusText = excerpt(selected.Text, 60)
			if dto.FocusText == "" {
				dto.FocusText = "Фото"
			}
		}
	}
	b := h.bundle.Get()
	o.KB = threadKeyboard(b, *v, v.page, len(pages), selected, next, now, g.GiftDeadline)
	if v.page == 0 && v.replyID == 0 && len(items) > 0 && items[len(items)-1].Direction == "from" {
		reply := telegram.Button{Text: b.Button("chat_reply"), Data: "chat:reply:" + itoa(items[len(items)-1].ID)}
		o.KB = append(telegram.InlineKeyboard{{reply}}, o.KB...)
	}
	o.HTML, err = b.Render("chat.history", dto)
	return err
}

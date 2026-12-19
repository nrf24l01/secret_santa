package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"santa/internal/domain"
	"santa/internal/messages"
	"santa/internal/repository"
	"santa/internal/service/chat"
	"santa/internal/service/registration"
	"santa/internal/service/wishlist"
	"santa/internal/session"
	"santa/internal/telegram"
	"santa/internal/worker"
)

// compile-time check: sql import used by ensureUser fallback.
var _ = sql.ErrNoRows

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func envGet(k string) string { return os.Getenv(k) }

// participant is the enriched view of a membership row.
type participant struct {
	id                int64
	status            domain.ParticipantStatus
	giftReady         bool
	recipientID       int64
	recipientName     string
	recipientUsername string
	giverID           int64
}

// currentGame returns the single non-terminal game (or error).
func (h *Hub) currentGame(ctx context.Context, tx repository.DBTX) (domain.Game, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT id, title, status, timezone, COALESCE(registration_deadline,0), COALESCE(gift_deadline,0), budget, rules
		FROM games WHERE status IN ('DRAFT','REGISTRATION','WAITING','ACTIVE') LIMIT 1`)
	var g domain.Game
	var status string
	err := row.Scan(&g.ID, &g.Title, &status, &g.Timezone, &g.RegistrationDeadline, &g.GiftDeadline, &g.Budget, &g.Rules)
	if err != nil {
		return domain.Game{}, fmt.Errorf("no current game")
	}
	g.Status = domain.GameStatus(status)
	return g, nil
}

// participant loads membership plus assignment counterparts.
func (h *Hub) participant(ctx context.Context, tx repository.DBTX, userID, gameID int64) (participant, bool) {
	var p participant
	var status string
	var ready int
	err := tx.QueryRowContext(ctx, `
		SELECT id, status, gift_ready FROM participants WHERE game_id=? AND user_id=?`, gameID, userID).Scan(&p.id, &status, &ready)
	if err != nil {
		return p, false
	}
	p.status = domain.ParticipantStatus(status)
	p.giftReady = ready == 1
	// Whom this participant gives to.
	_ = tx.QueryRowContext(ctx, `
		SELECT r.id, u.display_name, COALESCE(u.username,'')
		FROM assignments a
		JOIN participants r ON r.id = a.receiver_id
		JOIN users u ON u.id = r.user_id
		WHERE a.game_id=? AND a.giver_id=?`, gameID, p.id).Scan(&p.recipientID, &p.recipientName, &p.recipientUsername)
	// Who gives to this participant (never disclosed to the user).
	_ = tx.QueryRowContext(ctx, `
		SELECT a.giver_id FROM assignments a WHERE a.game_id=? AND a.receiver_id=?`, gameID, p.id).Scan(&p.giverID)
	return p, true
}

// join handles registration acceptance.
func (h *Hub) join(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	res, err := h.regSvc.Join(ctx, tx, registration.User{TelegramID: env.From.ID, DisplayName: env.From.DisplayName, Username: env.From.Username}, userID, h.envGameIDTx(ctx, tx))
	if err != nil {
		return h.Render(ctx, env.ChatID, "registration.closed", nil, nil)
	}
	if res.AlreadyRegistered {
		return h.showMenu(ctx, tx, env, userID)
	}
	if err := h.Render(ctx, env.ChatID, "registration.registered", messages.RegisteredDTO{}, replyKeyboard(h.bundle.Get(), "skip")); err != nil {
		return err
	}
	return h.sessions.SetTxf(ctx, tx, userID, sessionAwaitingWishlist, "", h.envGameIDTx(ctx, tx))
}

// decline handles explicit refusal (idempotent, no registration).
func (h *Hub) decline(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	_, _ = h.regSvc.Decline(ctx, tx, userID, h.envGameIDTx(ctx, tx))
	return h.showMenu(ctx, tx, env, userID)
}

// withdraw handles self-service withdrawal.
func (h *Hub) withdraw(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	_, err := h.regSvc.Withdraw(ctx, tx, userID, h.envGameIDTx(ctx, tx))
	if err != nil {
		return h.showMenu(ctx, tx, env, userID)
	}
	return h.showMenu(ctx, tx, env, userID)
}

// envGameID resolves the current game using the caller's transaction.
func (h *Hub) envGameIDTx(ctx context.Context, tx repository.DBTX) int64 {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return 0
	}
	return g.ID
}

// startWishEdit begins the wishlist input session.
func (h *Hub) startWishEdit(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return h.Render(ctx, env.ChatID, "user.no_game", messages.NoGameDTO{}, nil)
	}
	p, found := h.participant(ctx, tx, userID, g.ID)
	if !found || p.status != domain.PartRegistered {
		return nil
	}
	if err := h.sessions.SetTxf(ctx, tx, userID, sessionAwaitingWishlist, "", g.ID); err != nil {
		return err
	}
	cur, has, _, _ := h.wishSvc.Latest(ctx, tx, p.id)
	dto := messages.WishlistCurrentDTO{Content: cur, HasContent: has, Editing: true}
	return h.Render(ctx, env.ChatID, "wishlist.current", dto, replyKeyboard(h.bundle.Get(), "cancel"))
}

// saveWishlist consumes wishlist free text.
func (h *Hub) saveWishlist(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		_ = session.ClearTxf(ctx, tx, userID)
		return h.Render(ctx, env.ChatID, "user.no_game", messages.NoGameDTO{}, nil)
	}
	p, found := h.participant(ctx, tx, userID, g.ID)
	if !found || p.status != domain.PartRegistered {
		_ = session.ClearTxf(ctx, tx, userID)
		return nil
	}
	if strings.TrimSpace(env.Text) == "" || len([]rune(env.Text)) > wishlist.MaxLength {
		if err := h.Render(ctx, env.ChatID, "wishlist.current", messages.WishlistCurrentDTO{Invalid: true}, replyKeyboard(h.bundle.Get(), "cancel")); err != nil {
			return err
		}
		h.pending[len(h.pending)-1].panel = &panelView{}
		return nil
	}
	if g.GiftDeadline != 0 && g.GiftDeadline <= h.clk.Now().UnixMilli() {
		_ = session.ClearTxf(ctx, tx, userID)
		return h.showMenu(ctx, tx, env, userID)
	}
	if _, _, err := h.wishSvc.Save(ctx, tx, p.id, env.Text); err != nil {
		return err
	}
	if err := session.ClearTxf(ctx, tx, userID); err != nil {
		return err
	}
	if err := h.renderWishes(ctx, tx, env, userID, true); err != nil {
		return err
	}
	o := &h.pending[len(h.pending)-1]
	o.panel = &panelView{}
	o.cleanupID = env.MessageID
	return nil
}

func escapeErr(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

// showOwnWishes renders the current wishlist.
func (h *Hub) showOwnWishes(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	return h.renderWishes(ctx, tx, env, userID, false)
}

func (h *Hub) renderWishes(ctx context.Context, tx repository.DBTX, env Envelope, userID int64, saved bool) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return h.Render(ctx, env.ChatID, "user.no_game", messages.NoGameDTO{}, nil)
	}
	p, found := h.participant(ctx, tx, userID, g.ID)
	if !found {
		return nil
	}
	cur, has, _, err := h.wishSvc.Latest(ctx, tx, p.id)
	if err != nil {
		return err
	}
	dto := messages.WishlistCurrentDTO{Content: cur, HasContent: has, Saved: saved}
	keys := []string{"edit_wishes"}
	if has {
		keys = append(keys, "delete_wishes")
	}
	return h.Render(ctx, env.ChatID, "wishlist.current", dto, replyKeyboard(h.bundle.Get(), append(keys, "back")...))
}

// deleteWishlist removes the wishlist (creates an empty revision).
func (h *Hub) deleteWishlist(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	p, found := h.participant(ctx, tx, userID, g.ID)
	if !found {
		return nil
	}
	if _, _, err := h.wishSvc.Save(ctx, tx, p.id, ""); err != nil {
		return err
	}
	return h.showOwnWishes(ctx, tx, env, userID)
}

// showRecipient shows the assigned recipient and their current wishes.
func (h *Hub) showRecipient(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return h.Render(ctx, env.ChatID, "user.no_game", messages.NoGameDTO{}, nil)
	}
	p, found := h.participant(ctx, tx, userID, g.ID)
	if !found || p.recipientID == 0 {
		return h.Render(ctx, env.ChatID, "game.waiting", messages.WaitingDTO{Title: g.Title}, nil)
	}
	cur, has, _, _ := h.wishSvc.Latest(ctx, tx, p.recipientID)
	dto := messages.AssignmentDTO{
		RecipientName:     p.recipientName,
		RecipientUsername: p.recipientUsername,
		Wishlist:          cur,
		HasWishlist:       has,
		GiftDeadline:      g.GiftDeadline,
		Timezone:          g.Timezone,
	}
	return h.Render(ctx, env.ChatID, "game.assignment", dto, replyKeyboard(h.bundle.Get(), "chat_recipient", "back"))
}

// startChatCompose opens an anonymous chat input session.
func (h *Hub) startChatCompose(ctx context.Context, tx repository.DBTX, env Envelope, userID int64, toSanta bool) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return h.Render(ctx, env.ChatID, "user.no_game", messages.NoGameDTO{}, nil)
	}
	p, found := h.participant(ctx, tx, userID, g.ID)
	if !found || p.recipientID == 0 {
		return h.Render(ctx, env.ChatID, "game.waiting", messages.WaitingDTO{Title: g.Title}, nil)
	}
	state := sessionAwaitingChatRecipient
	dto := messages.ChatComposeDTO{RecipientName: p.recipientName}
	if toSanta {
		state = sessionAwaitingChatSanta
		dto.ToSanta = true
	}
	if err := h.sessions.SetTxf(ctx, tx, userID, state, "0|0", g.ID); err != nil {
		return err
	}
	return h.RenderPrompt(ctx, env.ChatID, userID, "chat.compose", dto, replyKeyboard(h.bundle.Get(), "chat_history", "cancel"))
}

// parseChatSessionPayload decodes "<replyID>|<promptMsgID>|<replyText>"
// (shorter legacy forms accepted; replyText may be empty).
func parseChatSessionPayload(payload string) (replyID, promptMsgID int64, replyText string) {
	parts := strings.SplitN(payload, "|", 3)
	if len(parts) == 0 {
		return 0, 0, ""
	}
	replyID = atoi64(parts[0])
	if len(parts) >= 2 {
		promptMsgID = atoi64(parts[1])
	}
	if len(parts) == 3 {
		replyText = parts[2]
	}
	return replyID, promptMsgID, replyText
}

// editChatStatus buffers an in-place edit of the prompt message into the
// given status template. When the prompt is unknown a fresh status message
// is sent instead.
func (h *Hub) editChatStatus(ctx context.Context, env Envelope, promptMsgID, notifID int64, text string, hasPhoto bool, replyText string, minutes int) error {
	b := h.bundle.Get()
	if b == nil {
		return nil
	}
	html, err := b.Render("chat.status_queued", messages.ChatStatusDTO{
		Text: text, HasPhoto: hasPhoto, ReplyToText: replyText, HasReplyTo: replyText != "",
		Minutes: minutes, HasMinutes: minutes > 0,
	})
	if err != nil {
		return nil
	}
	// Delivery-control buttons are tied to the notification; the sender
	// manages the delay from their own private chat only.
	kb := replyKeyboard(h.bundle.Get(), "chat_history")
	if notifID != 0 {
		kb = telegram.InlineKeyboard{
			{{Text: "Отправить сейчас", Data: "chat:sendnow:" + itoa(notifID)}},
			{{Text: "+1 час", Data: "chat:delay:" + itoa(notifID)}},
			{telegram.Button{Text: b.Button("chat_history"), Data: "chat:history"}},
		}
	}
	if promptMsgID != 0 {
		h.pending = append(h.pending, Outbound{ChatID: env.ChatID, HTML: html, KB: kb, EditOf: promptMsgID})
		return nil
	}
	h.pending = append(h.pending, Outbound{ChatID: env.ChatID, HTML: html, KB: kb})
	return nil
}

// pendingMinutes returns the remaining send-window size in whole minutes
// for a pending chat notification (0 when unknown/already due).
func (h *Hub) pendingMinutes(ctx context.Context, tx repository.DBTX, notifID int64) int {
	var at int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(next_attempt_at,0) FROM notifications WHERE id=? AND status='PENDING' AND type='CHAT'`,
		notifID).Scan(&at); err != nil || at == 0 {
		return 0
	}
	remaining := time.UnixMilli(at).Sub(h.clk.Now())
	if os.Getenv("SANTA_DEBUG_MIN") != "" {
		println("DEBUG pendingMinutes at=", at, "now=", h.clk.Now().UnixMilli(), "remaining_min=", int(remaining/time.Minute))
	}
	if remaining <= 0 {
		return 0
	}
	return int(remaining / time.Minute)
}

// sendChat consumes chat free text and routes it anonymously.
func (h *Hub) sendChat(ctx context.Context, tx repository.DBTX, env Envelope, userID int64, toSanta bool) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		_ = session.ClearTxf(ctx, tx, userID)
		return nil
	}
	p, found := h.participant(ctx, tx, userID, g.ID)
	if !found {
		_ = session.ClearTxf(ctx, tx, userID)
		return nil
	}
	sess, serr := h.sessions.GetTx(ctx, tx, userID)
	if serr != nil {
		return nil
	}
	sessionPayload := sess.Payload
	_, promptMsgID, _ := parseChatSessionPayload(sessionPayload)
	var replyTo *int64
	target := chat.TargetRecipient
	if toSanta {
		target = chat.TargetSanta
	}
	text := env.Text
	if env.PhotoFileID != "" && env.Caption != "" {
		text = env.Caption // photo captions arrive as Caption, not Text
	}
	msgID, notifID, err := h.chatSvc.Send(ctx, tx, p.id, text, target, env.PhotoFileID, promptMsgID, replyTo)
	if err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	_ = msgID
	_ = session.ClearTxf(ctx, tx, userID)
	minutes := h.pendingMinutes(ctx, tx, notifID)
	return h.editChatStatus(ctx, env, promptMsgID, notifID, text, env.PhotoFileID != "", "", minutes)
}

// sendChatReply consumes reply free text bound to a message reference.
func (h *Hub) sendChatReply(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		_ = session.ClearTxf(ctx, tx, userID)
		return nil
	}
	p, found := h.participant(ctx, tx, userID, g.ID)
	if !found {
		_ = session.ClearTxf(ctx, tx, userID)
		return nil
	}
	sess, serr := h.sessions.GetTx(ctx, tx, userID)
	if serr != nil {
		return nil
	}
	replyID, promptMsgID, replyText := parseChatSessionPayload(sess.Payload)
	if replyID == 0 {
		return nil
	}
	text := env.Text
	if env.PhotoFileID != "" && env.Caption != "" {
		text = env.Caption
	}
	var notifID int64
	_, notifID, err = h.chatSvc.Send(ctx, tx, p.id, text, chat.TargetSanta, env.PhotoFileID, promptMsgID, &replyID)
	if err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	_ = session.ClearTxf(ctx, tx, userID)
	minutes := h.pendingMinutes(ctx, tx, notifID)
	return h.editChatStatus(ctx, env, promptMsgID, notifID, text, env.PhotoFileID != "", replyText, minutes)
}

// showHistory renders the conversation history (both channels, sorted).
func (h *Hub) showHistory(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	p, found := h.participant(ctx, tx, userID, g.ID)
	if !found {
		return nil
	}
	fromSanta, _ := h.chatSvc.History(ctx, tx, p.id, chat.SideFromSanta)
	toRecipient, _ := h.chatSvc.History(ctx, tx, p.id, chat.SideToRecipient)
	all := append(fromSanta, toRecipient...)
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	dto := messages.ChatHistoryDTO{Messages: historyDTO(all)}
	return h.Render(ctx, env.ChatID, "chat.history", dto, replyKeyboard(h.bundle.Get(), "main_menu"))
}

func historyDTO(items []chat.HistoryItem) []messages.ChatHistoryItem {
	out := make([]messages.ChatHistoryItem, 0, len(items))
	for _, it := range items {
		out = append(out, messages.ChatHistoryItem{Direction: it.Direction, Text: it.Text, Photo: it.PhotoFileID != ""})
	}
	return out
}

// showStatus renders game status for participants.
func (h *Hub) showStatus(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	return h.showMenu(ctx, tx, env, userID)
}

// showHelp renders command help from templates.
func (h *Hub) showHelp(ctx context.Context, tx repository.DBTX, env Envelope) error {
	b := h.bundle.Get()
	var sb strings.Builder
	sb.WriteString("<b>Команды</b>\n")
	for _, id := range []string{"start", "join", "leave", "wish", "my_wish", "recipient", "ask", "santa", "chats", "status", "ready", "cancel", "help"} {
		if d := b.CmdDescription(id); d != "" {
			fmt.Fprintf(&sb, "/%s — %s\n", id, d)
		}
	}
	return h.RenderText(ctx, env.ChatID, sb.String(), replyKeyboard(b, "back"))
}

// showTerminal renders FINISHED/CANCELLED view with read-only assignment.
func (h *Hub) showTerminal(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	var g struct {
		id     int64
		title  string
		status string
	}
	err := tx.QueryRowContext(ctx, `
		SELECT id, title, status FROM games
		WHERE status IN ('FINISHED','CANCELLED') ORDER BY id DESC LIMIT 1`).Scan(&g.id, &g.title, &g.status)
	if err != nil {
		return h.Render(ctx, env.ChatID, "user.no_game", messages.NoGameDTO{}, nil)
	}
	var p participant
	var pStatus string
	var pReady int
	_ = tx.QueryRowContext(ctx, `
		SELECT p.id, p.status, p.gift_ready FROM participants p WHERE p.game_id=? AND p.user_id=?`,
		g.id, userID).Scan(&p.id, &pStatus, &pReady)
	dto := messages.FinishedDTO{Title: g.title, Status: g.status}
	if p.id != 0 {
		var rid int64
		var name string
		if err := tx.QueryRowContext(ctx, `
			SELECT r.id, u.display_name FROM assignments a
			JOIN participants r ON r.id=a.receiver_id JOIN users u ON u.id=r.user_id
			WHERE a.game_id=? AND a.giver_id=?`, g.id, p.id).Scan(&rid, &name); err == nil {
			dto.HasAssignment = true
			dto.RecipientName = name
		}
	}
	return h.Render(ctx, env.ChatID, "game.finished", dto, nil)
}

// enqueueAnnouncement queues a broadcast for registered participants.
func (h *Hub) enqueueAnnouncement(ctx context.Context, tx repository.DBTX, gameID int64, text string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT u.telegram_id FROM participants p JOIN users u ON u.id=p.user_id
		WHERE p.game_id=? AND p.status=?`, gameID, domain.PartRegistered)
	if err != nil {
		return err
	}
	var chats []int64
	for rows.Next() {
		var c int64
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return err
		}
		chats = append(chats, c)
	}
	rows.Close()
	payload, _ := json.Marshal(map[string]any{"Text": text})
	for _, chatID := range chats {
		if _, err := worker.Enqueue(ctx, tx, worker.Notification{
			GameID: gameID, TelegramChatID: chatID, Type: "ANNOUNCEMENT",
			TemplateID: "admin.broadcast", Payload: payload,
			Idempotency: fmt.Sprintf("broadcast_%d_%d_%s", gameID, chatID, textHash(text)),
		}); err != nil {
			return err
		}
	}
	return nil
}

func textHash(s string) string {
	var sum int64
	for _, r := range s {
		sum = sum*31 + int64(r)
	}
	return fmt.Sprint(sum)
}

func jsonMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

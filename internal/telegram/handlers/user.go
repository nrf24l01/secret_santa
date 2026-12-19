package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/domain"
	"santa/internal/logx"
	"santa/internal/messages"
	"santa/internal/repository"
	"santa/internal/service/chat"
	"santa/internal/service/draw"
	"santa/internal/service/game"
	"santa/internal/service/gift"
	"santa/internal/service/registration"
	"santa/internal/service/rules"
	"santa/internal/service/wishlist"
	"santa/internal/session"
	"santa/internal/telegram"
)

// Envelope is the handler-level view of an update.
type Envelope = telegram.Envelope

// User is the trusted identity view.
type User = telegram.User

// timeNow/timeVal aliases for deadline parsing.
type timeNow = time.Time
type timeVal = time.Time

// Hub wires transport envelopes to services and renders responses.
// Outbound is one rendered message buffered until the transaction commits.
// EditOf non-zero means the message edits a previously sent bot message
// instead of sending a new one. CapturePromptFor stores the sent Telegram
// message ID into that user's session payload (prompt binding).
type Outbound struct {
	ChatID           int64
	HTML             string
	KB               telegram.InlineKeyboard
	EditOf           int64
	CapturePromptFor int64
	panel            *panelView
	cleanupID        int64
	moveDown         bool
}

type Hub struct {
	panelMu       sync.Mutex
	callbackMsgID int64 // message a pressed button is attached to
	pending       []Outbound
	db            *db.DB
	clk           clock.Clock
	sender        Sender
	sessions      *session.Store
	bundle        *messages.Atomic
	tplDir        string

	gameSvc  *game.Service
	regSvc   *registration.Service
	wishSvc  *wishlist.Service
	chatSvc  *chat.Service
	drawSvc  *draw.Service
	rulesSvc *rules.Service
	giftSvc  *gift.Service

	ordinaryAdmins []int64
	superAdmins    []int64
	log            *slog.Logger
}

// Sender is the outbound message sink.
type Sender interface {
	SendMessage(ctx context.Context, chatID int64, html string, kb telegram.InlineKeyboard) (int64, error)
	SendPhoto(ctx context.Context, chatID int64, fileID, caption string, kb telegram.InlineKeyboard) (int64, error)
	EditMessage(ctx context.Context, chatID, msgID int64, html string, kb telegram.InlineKeyboard) error
	AnswerCallback(ctx context.Context, callbackID, text string) error
}

// NewHub builds the handler hub.
func NewHub(d *db.DB, clk clock.Clock, sender Sender, admins, superAdmins []int64, log *slog.Logger) (*Hub, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	tplDir := templatesDir()
	bundle, err := messages.Load(tplDir)
	if err != nil {
		// Invalid initial templates must fail startup (spec section 12.2).
		return nil, fmt.Errorf("handlers: %v", err)
	}
	at := messages.NewAtomic()
	at.Swap(bundle)
	h := &Hub{
		db: d, clk: clk, sender: sender, tplDir: tplDir,
		sessions:       session.NewStore(d.DB, clk),
		bundle:         at,
		ordinaryAdmins: admins,
		superAdmins:    superAdmins,
		log:            log,
	}
	h.gameSvc = game.NewService(d, clk, log)
	h.regSvc = registration.NewService(d.DB, clk, adminUnion(admins, superAdmins), log)
	h.wishSvc = wishlist.NewService(d.DB, clk, log)
	h.chatSvc = chat.NewService(d.DB, clk, log)
	h.drawSvc = draw.NewService(d.DB, clk, draw.CryptoRand{}, adminUnion(admins, superAdmins), log)
	h.rulesSvc = rules.NewService(d.DB, clk, log)
	h.giftSvc = gift.NewService(d.DB, clk, log)
	return h, nil
}

func logx2(err error) string { return fmt.Sprint(err) }

func adminUnion(admins, superAdmins []int64) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, id := range admins {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, id := range superAdmins {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// templatesDir resolves the template directory (fixed paths, env override).
func templatesDir() string {
	if v := envOr("SANTA_TEMPLATES", ""); v != "" {
		return v
	}
	if pathExists("/app/templates/manifest.yaml") {
		return "/app/templates"
	}
	for _, c := range []string{"templates", "../templates", "../../templates", "../../../templates"} {
		if pathExists(c + "/manifest.yaml") {
			return c
		}
	}
	return "templates"
}

func envOr(key, def string) string {
	if v := envGet(key); v != "" {
		return v
	}
	return def
}

func isSuperAdmin(h *Hub, id int64) bool {
	for _, v := range h.superAdmins {
		if v == id {
			return true
		}
	}
	return false
}

func isAdmin(h *Hub, id int64) bool {
	for _, v := range h.ordinaryAdmins {
		if v == id {
			return true
		}
	}
	return isSuperAdmin(h, id)
}

// replyKeyboard builds a column layout: one button per row.
func replyKeyboard(b *messages.Bundle, keys ...string) telegram.InlineKeyboard {
	var kb telegram.InlineKeyboard
	for _, k := range keys {
		kb = append(kb, []telegram.Button{{Text: b.Button(k), Data: "btn:" + k}})
	}
	return kb
}

func itoa(v int64) string { return fmt.Sprint(v) }

// Render renders HTML into the outbound buffer; messages are sent only
// after the surrounding transaction commits (no network in transactions).
func (h *Hub) Render(ctx context.Context, chatID int64, templateID string, data any, kb telegram.InlineKeyboard) error {
	b := h.bundle.Get()
	if b == nil {
		return telegram.Permanent(fmt.Errorf("templates not loaded"))
	}
	html, err := b.Render(templateID, data)
	if err != nil {
		return telegram.Permanent(err)
	}
	h.pending = append(h.pending, Outbound{ChatID: chatID, HTML: html, KB: kb, EditOf: h.callbackMsgID})
	return nil
}

// RenderPrompt buffers the chat input prompt and binds its sent message ID
// to the user's session so the reply can edit it into a status line.
func (h *Hub) RenderPrompt(ctx context.Context, chatID, userID int64, templateID string, data any, kb telegram.InlineKeyboard) error {
	b := h.bundle.Get()
	if b == nil {
		return telegram.Permanent(fmt.Errorf("templates not loaded"))
	}
	html, err := b.Render(templateID, data)
	if err != nil {
		return telegram.Permanent(err)
	}
	h.pending = append(h.pending, Outbound{ChatID: chatID, HTML: html, KB: kb, EditOf: h.callbackMsgID, CapturePromptFor: userID})
	return nil
}

// RenderText buffers pre-rendered HTML (composed by trusted code paths).
func (h *Hub) RenderText(ctx context.Context, chatID int64, html string, kb telegram.InlineKeyboard) error {
	h.pending = append(h.pending, Outbound{ChatID: chatID, HTML: html, KB: kb, EditOf: h.callbackMsgID})
	return nil
}

// Flush sends all buffered messages after the transaction committed.
func (h *Hub) Flush(ctx context.Context) error {
	pending := h.pending
	h.pending = nil
	var firstErr error
	for _, o := range pending {
		if o.panel != nil {
			if err := h.flushPanel(ctx, o); err != nil && firstErr == nil {
				firstErr = err
			}
			continue
		}
		if o.EditOf != 0 {
			// In-place UI update: edit the message the button was pressed
			// on. Edit failures (identical text, message too old) are
			// cosmetic and must never fail the operation.
			if err := h.sender.EditMessage(ctx, o.ChatID, o.EditOf, o.HTML, o.KB); err != nil {
				h.log.Debug("ui.edit.skipped", slog.String("error_kind", logx.SafeErr(err)))
			}
			continue
		}
		msgID, err := h.sender.SendMessage(ctx, o.ChatID, o.HTML, o.KB)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if o.CapturePromptFor != 0 && msgID != 0 {
			h.bindPromptToSession(ctx, o.CapturePromptFor, msgID)
		}
	}
	return firstErr
}

// bindPromptToSession records the prompt message's Telegram ID in the
// user's chat-session payload so the reply can be edited into a status
// line. The payload format is "<replyID>|<promptMsgID>".
func (h *Hub) bindPromptToSession(ctx context.Context, userID, promptMsgID int64) {
	var payload string
	if err := h.db.QueryRowContext(ctx, `SELECT payload FROM user_sessions WHERE user_id=?`, userID).Scan(&payload); err != nil {
		return
	}
	reply := "0"
	if parts := strings.SplitN(payload, "|", 2); len(parts) == 2 && parts[0] != "" {
		reply = parts[0]
	}
	newPayload := reply + "|" + fmt.Sprint(promptMsgID)
	_, _ = h.db.ExecContext(ctx, `UPDATE user_sessions SET payload=? WHERE user_id=?`, newPayload, userID)
}

// answerCallback acknowledges a callback query promptly.
func (h *Hub) answerCallback(ctx context.Context, env Envelope) {
	if env.Type == "callback" && env.CallbackID != "" {
		_ = h.sender.AnswerCallback(ctx, env.CallbackID, "")
	}
}

// HandleEnvelopeTx processes an envelope within a caller-owned transaction
// (used by the router, which owns the dedup transaction). Every handled
// update produces a phase=start / phase=done pair of user.action records
// with the actor ID and a per-operation correlation ID.
func (h *Hub) HandleEnvelopeTx(ctx context.Context, tx repository.DBTX, env Envelope) error {
	h.pending = nil // stale buffer from a previous failed handling is dropped
	h.callbackMsgID = 0
	if env.Type == "callback" {
		h.callbackMsgID = env.CallbackMsgID
	}
	h.answerCallback(ctx, env)
	userID, err := ensureUser(ctx, tx, env.From)
	if err != nil {
		return err
	}
	category := actionCategory(env)
	opID := newOperationID()
	h.logUserPhase(slog.LevelDebug, env, category, "start", opID)
	if err := h.dispatch(ctx, tx, env, userID); err != nil {
		h.logUserPhase(slog.LevelWarn, env, category, "failed", opID)
		return err
	}
	h.logUserPhase(slog.LevelDebug, env, category, "done", opID)
	return nil
}

// Bundle exposes the current template bundle (for the outbox renderer).
func (h *Hub) Bundle() *messages.Bundle { return h.bundle.Get() }

// RenderPayload renders a stored payload snapshot via the trusted bundle.
func (h *Hub) RenderPayload(templateID string, payload json.RawMessage) (string, error) {
	b := h.bundle.Get()
	if b == nil {
		return "", fmt.Errorf("templates not loaded")
	}
	data, err := decodePayload(templateID, payload)
	if err != nil {
		return "", err
	}
	return b.Render(templateID, data)
}

// Scheduler exposes the deadline scheduler loop.
func (h *Hub) Scheduler() *schedulerLoop {
	return &schedulerLoop{db: h.db, svc: h.gameSvc, log: h.log}
}

// processOnce runs one scheduler cycle inside its own short transaction.
func (s *schedulerLoop) processOnce(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := s.svc.ProcessDueEvents(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// schedulerLoop drives scheduled events.
type schedulerLoop struct {
	db  *db.DB
	svc *game.Service
	log *slog.Logger
}

// Run processes due events every 30 seconds until ctx is cancelled.
func (s *schedulerLoop) Run(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.processOnce(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("scheduler.event.failed", slog.String("error_kind", logx.SafeErr(err)))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// CommandSets builds the Telegram command sets from template descriptions.
func (h *Hub) CommandSets() []commandSet {
	b := h.bundle.Get()
	if b == nil {
		return nil
	}
	var userCmds []telegramCmd
	for _, id := range []string{"start", "join", "leave", "wish", "my_wish", "recipient", "ask", "santa", "chats", "status", "cancel", "help"} {
		userCmds = append(userCmds, telegramCmd{Command: id, Description: b.CmdDescription(id)})
	}
	var adminCmds []telegramCmd
	for _, id := range []string{"admin", "create_game", "settings", "open_registration", "close_registration", "extend_registration", "users", "kick", "stats", "start_game", "broadcast", "retry_notifications", "reload_templates", "finish_game", "cancel_game"} {
		adminCmds = append(adminCmds, telegramCmd{Command: id, Description: b.CmdDescription(id)})
	}
	var superCmds []telegramCmd
	for _, id := range []string{"superadmin", "assignment_rules", "check_assignment_rules"} {
		superCmds = append(superCmds, telegramCmd{Command: id, Description: b.CmdDescription(id)})
	}
	return []commandSet{
		{Scope: scopeDefault, Commands: userCmds},
		{Scope: scopeAllPrivateAdmins, Commands: adminCmds},
		{Scope: scopeAllPrivateSuperAdmins, Commands: superCmds},
	}
}

// dispatch now takes the resolved user ID.
func (h *Hub) HandleEnvelope(ctx context.Context, env Envelope) error {
	h.pending = nil // stale buffer from a previous failed handling is dropped
	h.callbackMsgID = 0
	if env.Type == "callback" {
		h.callbackMsgID = env.CallbackMsgID
	}
	h.answerCallback(ctx, env)
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	userID, err := ensureUser(ctx, tx, env.From)
	if err != nil {
		return err
	}
	category := actionCategory(env)
	opID := newOperationID()
	h.logUserPhase(slog.LevelDebug, env, category, "start", opID)
	if err := h.dispatch(ctx, tx, env, userID); err != nil {
		h.logUserPhase(slog.LevelWarn, env, category, "failed", opID)
		return err
	}
	if err := tx.Commit(); err != nil {
		h.logUserPhase(slog.LevelWarn, env, category, "failed", opID)
		return err
	}
	h.logUserPhase(slog.LevelDebug, env, category, "done", opID)
	return h.Flush(ctx)
}

// actionCategory derives a privacy-safe action label for logs: the command
// word for commands, the callback action prefix (without IDs) for callback
// presses, and the session state name for free text. Message text, raw
// callback data, and rule/counterpart identifiers are never logged
// (spec section 16.3).
func actionCategory(env Envelope) string {
	switch {
	case env.Type == "message" && strings.HasPrefix(env.Text, "/"):
		fields := strings.Fields(env.Text)
		return strings.TrimSuffix(fields[0], "@me")
	case env.Type == "callback":
		parts := strings.SplitN(env.CallbackData, ":", 3)
		if len(parts) >= 2 {
			return parts[0] + ":" + parts[1]
		}
		return parts[0]
	default:
		return "text"
	}
}

// logUserEvent records one user action with the actor ID and the action
// category. level picks INFO for state-changing actions and DEBUG for
// read-only views.
func (h *Hub) logUserEvent(level slog.Level, env Envelope, action string, fields ...slog.Attr) {
	args := make([]any, 0, 8+len(fields))
	args = append(args,
		slog.String("event", "user.action"),
		slog.String("component", "telegram"),
		slog.String("action", action),
		slog.Int64("actor", env.From.ID),
		slog.String("update_type", env.Type))
	for _, f := range fields {
		args = append(args, f)
	}
	h.log.Log(context.Background(), level, "user.action", args...)
}

// logUserPhase logs a user.action record with a lifecycle phase (start /
// done / failed) and a per-operation correlation ID. Mutating actions log
// at INFO so state changes are visible at the default level.
func (h *Hub) logUserPhase(level slog.Level, env Envelope, action, phase, opID string) {
	if mutatingActions[action] {
		level = slog.LevelInfo
	}
	h.logUserEvent(level, env, action,
		slog.String("phase", phase), slog.String("operation_id", opID))
}

// newOperationID returns a short opaque per-operation correlation ID.
func newOperationID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// mutatingActions lists action categories that change state; they are
// logged at INFO so they are visible at the default level. Everything else
// (menus, views, help) is logged at DEBUG.
var mutatingActions = map[string]bool{
	"reg:join": true, "reg:decline": true, "btn:join": true, "btn:decline": true,
	"btn:skip": true, "btn:withdraw": true, "wish:edit": true, "wish:delete": true,
	"chat:to_recipient": true, "chat:to_santa": true, "chat:reply": true,
	"adm:create_game": true, "adm:open_registration": true, "adm:close_registration": true,
	"adm:draw_confirm": true, "adm:broadcast_confirm": true, "adm:kick": true,
	"adm:cancel_game": true, "adm:finish_game": true, "adm:retry_notifications": true,
	"adm:reload_templates": true,
	"sadm:toggle":          true, "sadm:save": true, "sadm:save_empty": true, "sadm:clear": true,
	"/join": true, "/leave": true, "/wish": true, "/ask": true, "/santa": true,
	"/cancel": true, "/admin": true, "/create_game": true, "/settings": true,
	"/open_registration": true, "/close_registration": true, "/extend_registration": true,
	"/users": true, "/kick": true, "/stats": true, "/start_game": true,
	"/broadcast": true, "/retry_notifications": true, "/reload_templates": true,
	"/finish_game": true, "/cancel_game": true,
	"/superadmin": true, "/assignment_rules": true, "/check_assignment_rules": true,
}

func (h *Hub) dispatch(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	participantAction := false
	if env.Type == "callback" {
		for _, prefix := range []string{"btn:", "chat:", "wish:", "reg:"} {
			if strings.HasPrefix(env.CallbackData, prefix) {
				participantAction = true
			}
		}
	} else if strings.HasPrefix(env.Text, "/") {
		switch strings.TrimSuffix(strings.Fields(env.Text)[0], "@me") {
		case "/start", "/join", "/leave", "/wish", "/my_wish", "/recipient", "/ask", "/santa", "/chats", "/status", "/cancel", "/help":
			participantAction = true
		}
	}
	if participantAction {
		// Navigating away must never leave the old addressee armed.
		if err := session.ClearTxf(ctx, tx, userID); err != nil {
			return err
		}
	}
	if err := h.dispatchUpdate(ctx, tx, env, userID); err != nil {
		return err
	}
	if participantAction {
		for i := range h.pending {
			o := &h.pending[i]
			if o.panel == nil {
				o.panel = &panelView{}
			}
			o.cleanupID = env.MessageID
			o.moveDown = env.CallbackPhoto || env.Text == "/start"
		}
	}
	return nil
}

func (h *Hub) dispatchUpdate(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	if env.Type == "" {
		return nil
	}
	// Free text is logged inside freeText with the session state.
	if env.Type == "message" && !strings.HasPrefix(env.Text, "/") {
		return h.freeText(ctx, tx, env, userID)
	}
	// Commands first (spec section 14).
	if env.Type == "message" && strings.HasPrefix(env.Text, "/") {
		return h.command(ctx, tx, env, userID)
	}
	return h.callback(ctx, tx, env, userID)
}

func ensureUser(ctx context.Context, tx repository.DBTX, u User) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE telegram_id=?`, u.ID).Scan(&id)
	if err == nil {
		return id, nil
	}
	now := time.Now().UnixMilli()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO users (telegram_id, username, display_name, created_at, updated_at)
		VALUES (?, NULLIF(?,''), ?, ?, ?)
		ON CONFLICT (telegram_id) DO UPDATE SET display_name=excluded.display_name, updated_at=excluded.updated_at`,
		u.ID, u.Username, u.DisplayName, now, now)
	if err != nil {
		return 0, err
	}
	id, _ = res.LastInsertId()
	return id, nil
}

// command dispatches slash commands.
func (h *Hub) command(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	cmd := strings.Fields(env.Text)[0]
	cmd = strings.TrimSuffix(cmd, "@me")
	switch cmd {
	case "/start", "/cancel":
		return h.showMenu(ctx, tx, env, userID)
	case "/join":
		return h.join(ctx, tx, env, userID)
	case "/leave":
		return h.withdraw(ctx, tx, env, userID)
	case "/wish":
		return h.startWishEdit(ctx, tx, env, userID)
	case "/my_wish":
		return h.showOwnWishes(ctx, tx, env, userID)
	case "/recipient":
		return h.showRecipient(ctx, tx, env, userID)
	case "/ask":
		return h.startChatCompose(ctx, tx, env, userID, false)
	case "/santa":
		return h.startChatCompose(ctx, tx, env, userID, true)
	case "/chats":
		return h.showHistory(ctx, tx, env, userID)
	case "/status":
		return h.showStatus(ctx, tx, env, userID)
	case "/help":
		return h.showHelp(ctx, tx, env)
	case "/admin", "/create_game", "/settings", "/open_registration", "/close_registration",
		"/extend_registration", "/users", "/kick", "/stats", "/start_game", "/broadcast",
		"/retry_notifications", "/reload_templates", "/finish_game", "/cancel_game":
		if !isAdmin(h, env.From.ID) {
			return nil
		}
		return h.adminCommand(ctx, tx, env, userID, cmd)
	case "/superadmin", "/assignment_rules", "/check_assignment_rules":
		if !isSuperAdmin(h, env.From.ID) {
			return nil // silently denied for non-super-admins
		}
		return h.superAdminCommand(ctx, tx, env, userID, cmd)
	}
	return nil
}

var syncOnce sync.Once

func (h *Hub) showMenu(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		// No current game: show the most recent finished/cancelled game view.
		return h.showTerminal(ctx, tx, env, userID)
	}
	b := h.bundle.Get()
	switch g.Status {
	case domain.StatusDraft:
		return h.Render(ctx, env.ChatID, "user.no_game", messages.NoGameDTO{}, nil)
	case domain.StatusRegistration:
		p, found := h.participant(ctx, tx, userID, g.ID)
		if found && p.status == domain.PartRegistered {
			return h.Render(ctx, env.ChatID, "user.menu", userMenuDTO(h, g, p), replyKeyboard(b, "my_wishes", "withdraw"))
		}
		if found && p.status == domain.PartExcluded {
			return h.Render(ctx, env.ChatID, "registration.closed", nil, nil)
		}
		if g.RegistrationDeadline != 0 && h.clk.Now().UnixMilli() >= g.RegistrationDeadline {
			return h.Render(ctx, env.ChatID, "game.closed", messages.GameClosedDTO{Title: g.Title}, nil)
		}
		inv := messages.InvitationDTO{
			Title: g.Title, RegistrationDeadline: g.RegistrationDeadline,
			GiftDeadline: g.GiftDeadline, Timezone: g.Timezone,
		}
		return h.Render(ctx, env.ChatID, "registration.invitation", inv, replyKeyboard(b, "join", "decline"))
	case domain.StatusWaiting:
		p, found := h.participant(ctx, tx, userID, g.ID)
		if found && p.status == domain.PartRegistered {
			return h.Render(ctx, env.ChatID, "game.waiting", messages.WaitingDTO{Title: g.Title}, replyKeyboard(b, "my_wishes"))
		}
		return h.Render(ctx, env.ChatID, "game.closed", messages.GameClosedDTO{Title: g.Title}, nil)
	case domain.StatusActive:
		p, found := h.participant(ctx, tx, userID, g.ID)
		if !found || p.status != domain.PartRegistered {
			return h.Render(ctx, env.ChatID, "game.waiting", messages.WaitingDTO{Title: g.Title}, nil)
		}
		return h.Render(ctx, env.ChatID, "user.menu", userMenuDTO(h, g, p), activeKeyboard(b))
	default:
		// FINISHED/CANCELLED: read-only view of the most recent game.
		return h.showTerminal(ctx, tx, env, userID)
	}
}

func userMenuDTO(h *Hub, g domain.Game, p participant) messages.UserMenuDTO {
	dto := messages.UserMenuDTO{
		Title: g.Title, GiftDeadline: g.GiftDeadline,
		Timezone: g.Timezone, GiftReady: p.giftReady,
	}
	if p.recipientID != 0 {
		dto.HasRecipient = true
		dto.RecipientName = p.recipientName
		dto.RecipientUsername = p.recipientUsername
	}
	return dto
}

func activeKeyboard(b *messages.Bundle) telegram.InlineKeyboard {
	return telegram.InlineKeyboard{
		{telegram.Button{Text: b.Button("recipient_wishes"), Data: "wish:recipient"}},
		{telegram.Button{Text: b.Button("chat_recipient"), Data: "chat:to_recipient"}},
		{telegram.Button{Text: b.Button("chat_santa"), Data: "chat:to_santa"}},
		{telegram.Button{Text: b.Button("my_wishes"), Data: "btn:my_wishes"}},
	}
}

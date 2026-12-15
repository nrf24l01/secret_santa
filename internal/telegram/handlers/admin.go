package handlers

import (
	"context"
	"fmt"
	"strings"

	draw2 "santa/internal/service/draw"

	"santa/internal/domain"
	"santa/internal/messages"
	"santa/internal/repository"
	"santa/internal/session"
	"santa/internal/telegram"
)

// Session state aliases.
const (
	sessionAwaitingWishlist      = session.StateAwaitingWishlist
	sessionAwaitingChatRecipient = session.StateAwaitingChatToRecipient
	sessionAwaitingChatSanta     = session.StateAwaitingChatToSanta
	sessionAdminBroadcast        = session.StateAdminAwaitingBroadcast
	sessionAdminKick             = session.StateAdminAwaitingKick
	sessionAdminDrawConfirm      = session.StateAdminAwaitingDrawConfirm
	sessionAwaitingChatReply     = session.StateAwaitingChatReply
)

// telegram2 is a local alias for keyboard return values.
type telegram2 = telegram.InlineKeyboard

// keys returns the current bundle or panics-safe empty.
func keys() *messages.Bundle { return bundlePtr }

// bundlePtr is set by NewHub (kept as a package var for helper functions).
var bundlePtr *messages.Bundle

// replyKeyboardKeys builds a one-row keyboard from captions.
func replyKeyboardKeys(b *messages.Bundle, keys ...string) telegram.InlineKeyboard {
	var row []telegram.Button
	for _, k := range keys {
		row = append(row, telegram.Button{Text: b.Button(k), Data: "btn:" + k})
	}
	return telegram.InlineKeyboard{row}
}

func activeKeyboardKeys(b *messages.Bundle) telegram.InlineKeyboard {
	return activeKeyboard(b)
}

// freeText routes free text to the active session.
func (h *Hub) freeText(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	sess, err := h.sessions.GetTx(ctx, tx, userID)
	if err != nil {
		return nil // no session: ignore free text
	}
	switch sess.State {
	case sessionAwaitingWishlist:
		return h.saveWishlist(ctx, tx, env, userID)
	case sessionAwaitingChatRecipient, sessionAwaitingChatSanta:
		return h.sendChat(ctx, tx, env, userID, sess.State == sessionAwaitingChatSanta)
	case sessionAwaitingChatReply:
		replyID := atoi64(sess.Payload)
		return h.sendChatReply(ctx, tx, env, userID, replyID)
	case sessionAdminBroadcast:
		return h.broadcastText(ctx, tx, env, userID)
	case sessionAdminKick:
		return h.kickText(ctx, tx, env, userID)
	case session.StateAdminAwaitingGameTitle:
		return h.setTitle(ctx, tx, env, userID)
	case session.StateAdminAwaitingBudget:
		return h.setBudget(ctx, tx, env, userID)
	case session.StateAdminAwaitingRules:
		return h.setRules(ctx, tx, env, userID)
	case session.StateAdminAwaitingTimezone:
		return h.setTimezone(ctx, tx, env, userID)
	case session.StateAdminAwaitingRegDeadline:
		return h.setDeadline(ctx, tx, env, userID, true)
	case session.StateAdminAwaitingGiftDeadline:
		return h.setDeadline(ctx, tx, env, userID, false)
	}
	return nil
}

// callback dispatches inline keyboard presses.
func (h *Hub) callback(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	data := env.CallbackData
	switch {
	case data == "btn:join" || data == "reg:join":
		return h.join(ctx, tx, env, userID)
	case data == "btn:decline" || data == "reg:decline":
		return h.decline(ctx, tx, env, userID)
	case data == "btn:skip":
		_ = session.ClearTxf(ctx, tx, userID)
		return h.showMenu(ctx, tx, env, userID)
	case data == "btn:my_wishes":
		return h.showOwnWishes(ctx, tx, env, userID)
	case data == "btn:edit_wishes" || data == "wish:edit":
		return h.startWishEdit(ctx, tx, env, userID)
	case data == "btn:delete_wishes" || data == "wish:delete":
		return h.deleteWishlist(ctx, tx, env, userID)
	case data == "btn:rules":
		return h.showRules(ctx, tx, env, userID)
	case data == "btn:withdraw":
		return h.withdraw(ctx, tx, env, userID)
	case data == "btn:main_menu" || data == "btn:back" || data == "btn:cancel":
		_ = session.ClearTxf(ctx, tx, userID)
		return h.showMenu(ctx, tx, env, userID)
	case data == "wish:recipient":
		return h.showRecipient(ctx, tx, env, userID)
	case data == "chat:to_recipient":
		return h.startChatCompose(ctx, tx, env, userID, false)
	case data == "chat:to_santa":
		return h.startChatCompose(ctx, tx, env, userID, true)
	case data == "chat:history":
		return h.showHistory(ctx, tx, env, userID)
	case strings.HasPrefix(data, "chat:reply:"):
		replyID := atoi64(strings.TrimPrefix(data, "chat:reply:"))
		if err := h.sessions.SetTxf(ctx, tx, userID, sessionAwaitingChatReply, fmt.Sprint(replyID), 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Введите ответ:", replyKeyboard(h.bundle.Get(), "cancel"))
	case data == "gift:ready":
		return h.toggleReady(ctx, tx, env, userID)
	case strings.HasPrefix(data, "adm:"):
		if !isAdmin(h, env.From.ID) {
			return nil
		}
		return h.adminCallback(ctx, tx, env, userID, data)
	case strings.HasPrefix(data, "sadm:"):
		if !isSuperAdmin(h, env.From.ID) {
			return nil
		}
		return h.superAdminCallback(ctx, tx, env, userID, data)
	}
	return nil
}

// showRules renders game rules for participants.
func (h *Hub) showRules(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	dto := messages.RulesChangedDTO{Title: g.Title, Budget: g.Budget, Rules: g.Rules}
	return h.Render(ctx, env.ChatID, "game.rules_changed", dto, replyKeyboard(h.bundle.Get(), "back"))
}

// setTitle consumes the game title input.
func (h *Hub) setTitle(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	if err := h.gameSvc.SetTitle(ctx, tx, g.ID, env.Text); err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	_ = session.ClearTxf(ctx, tx, userID)
	return h.adminDashboard(ctx, tx, env)
}

func (h *Hub) setBudget(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	if err := h.gameSvc.SetBudget(ctx, tx, g.ID, env.Text); err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	_ = session.ClearTxf(ctx, tx, userID)
	return h.adminDashboard(ctx, tx, env)
}

func (h *Hub) setRules(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	if err := h.gameSvc.SetRules(ctx, tx, g.ID, env.Text); err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	_ = session.ClearTxf(ctx, tx, userID)
	return h.adminDashboard(ctx, tx, env)
}

func (h *Hub) setTimezone(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	if err := h.gameSvc.SetTimezone(ctx, tx, g.ID, env.Text); err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	_ = session.ClearTxf(ctx, tx, userID)
	return h.adminDashboard(ctx, tx, env)
}

// setDeadline consumes an absolute or relative deadline input.
func (h *Hub) setDeadline(ctx context.Context, tx repository.DBTX, env Envelope, userID int64, registration bool) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	t, err := parseDeadlineInput(env.Text, g.Timezone, h.clk.Now())
	if err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	if registration {
		err = h.gameSvc.SetRegistrationDeadline(ctx, tx, g.ID, t)
	} else {
		err = h.gameSvc.SetGiftDeadline(ctx, tx, g.ID, t)
	}
	if err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	_ = session.ClearTxf(ctx, tx, userID)
	return h.adminDashboard(ctx, tx, env)
}

func parseDeadlineInput(input, tz string, now timeNow) (timeVal, error) {
	return parseDeadline(input, tz, now)
}

// broadcastText consumes broadcast text and shows a preview.
func (h *Hub) broadcastText(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		_ = session.ClearTxf(ctx, tx, userID)
		return nil
	}
	_ = session.ClearTxf(ctx, tx, userID)
	// Preview with confirm button (plain text is escaped data).
	preview := "<b>Объявление</b>\n\n" + escapeErr(env.Text) + "\n\n[Подтвердить отправку]"
	kb := telegram.InlineKeyboard{{{Text: h.bundle.Get().Button("confirm"), Data: "adm:broadcast_confirm"}}}
	// Stash the text in the session payload for the confirm step.
	if err := h.sessions.SetTxf(ctx, tx, userID, sessionAdminBroadcast, env.Text, g.ID); err != nil {
		return err
	}
	return h.RenderText(ctx, env.ChatID, preview, kb)
}

// broadcastConfirm enqueues the stashed broadcast text.
func (h *Hub) broadcastConfirm(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	sess, err := h.sessions.GetTx(ctx, tx, userID)
	if err != nil || sess.State != sessionAdminBroadcast || sess.Payload == "" || strings.HasPrefix(sess.Payload, "draw:") {
		return h.RenderText(ctx, env.ChatID, "Нет текста объявления.", nil)
	}
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	if err := h.enqueueAnnouncement(ctx, tx, g.ID, sess.Payload); err != nil {
		return err
	}
	_ = session.ClearTxf(ctx, tx, userID)
	return h.RenderText(ctx, env.ChatID, "Объявление поставлено в очередь.", nil)
}

// kickText consumes a Telegram ID and excludes that participant.
func (h *Hub) kickText(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		_ = session.ClearTxf(ctx, tx, userID)
		return nil
	}
	_ = session.ClearTxf(ctx, tx, userID)
	var target int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE telegram_id=?`, env.Text).Scan(&target); err != nil {
		return h.RenderText(ctx, env.ChatID, "Участник не найден.", nil)
	}
	if err := h.regSvc.Exclude(ctx, tx, target, g.ID); err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	return h.adminParticipants(ctx, tx, env, g.ID)
}

// showDashboard renders the admin dashboard.
func (h *Hub) adminDashboard(ctx context.Context, tx repository.DBTX, env Envelope) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		kb := telegram.InlineKeyboard{{{Text: h.bundle.Get().Button("confirm"), Data: "adm:create_game"}}}
		return h.RenderText(ctx, env.ChatID, "Сейчас игры нет. Создать?", kb)
	}
	stats, _ := h.giftSvc.Stats(ctx, tx, g.ID)
	var b strings.Builder
	fmt.Fprintf(&b, "<b>%s</b>\n\n", escapeErr(g.Title))
	fmt.Fprintf(&b, "Статус: %s\n", statusLabel(g.Status))
	if g.RegistrationDeadline != 0 {
		fmt.Fprintf(&b, "Регистрация до %s.\n", h.formatDate(g.RegistrationDeadline, g.Timezone))
	}
	if g.GiftDeadline != 0 {
		fmt.Fprintf(&b, "Вручение до %s.\n", h.formatDate(g.GiftDeadline, g.Timezone))
	}
	if g.Budget != "" {
		fmt.Fprintf(&b, "Бюджет: %s.\n", escapeErr(g.Budget))
	}
	fmt.Fprintf(&b, "Участников: %d", stats.Participants)
	if g.Status == domain.StatusActive {
		fmt.Fprintf(&b, ", подарок готов: %d", stats.Ready)
	}
	b.WriteString("\n")
	kb := adminDashboardKeyboard(h.bundle.Get(), g.Status)
	return h.RenderText(ctx, env.ChatID, b.String(), kb)
}

func statusLabel(s domain.GameStatus) string {
	switch s {
	case domain.StatusDraft:
		return "черновик"
	case domain.StatusRegistration:
		return "регистрация открыта"
	case domain.StatusWaiting:
		return "ожидание жеребьёвки"
	case domain.StatusActive:
		return "идёт игра"
	case domain.StatusFinished:
		return "завершена"
	case domain.StatusCancelled:
		return "отменена"
	}
	return string(s)
}

func adminDashboardKeyboard(b *messages.Bundle, status domain.GameStatus) telegram.InlineKeyboard {
	var rows [][]telegram.Button
	btn := func(text, data string) []telegram.Button {
		return []telegram.Button{{Text: text, Data: data}}
	}
	switch status {
	case domain.StatusDraft:
		rows = append(rows,
			btn("Настройки", "adm:settings"),
			btn("Открыть регистрацию", "adm:open_registration"),
			btn("Отменить игру", "adm:cancel_game"))
	case domain.StatusRegistration:
		rows = append(rows,
			btn("Список участников", "adm:participants"),
			btn("Закрыть регистрацию", "adm:close_registration"),
			btn("Изменить дедлайн регистрации", "adm:extend_registration"),
			btn("Настройки", "adm:settings"),
			btn("Жеребьёвка", "adm:start_game"),
			btn("Объявление", "adm:broadcast"),
			btn("Отменить игру", "adm:cancel_game"))
	case domain.StatusWaiting:
		rows = append(rows,
			btn("Список участников", "adm:participants"),
			btn("Открыть регистрацию заново", "adm:open_registration"),
			btn("Жеребьёвка", "adm:start_game"),
			btn("Объявление", "adm:broadcast"),
			btn("Отменить игру", "adm:cancel_game"))
	case domain.StatusActive:
		rows = append(rows,
			btn("Список участников", "adm:participants"),
			btn("Настройки", "adm:settings"),
			btn("Проблемы доставки", "adm:delivery"),
			btn("Объявление", "adm:broadcast"),
			btn("Завершить игру", "adm:finish_game"),
			btn("Отменить игру", "adm:cancel_game"))
	}
	return rows
}

// showRules renders the game rules (admin view is participant view).
func (h *Hub) showRulesAdmin(ctx context.Context, tx repository.DBTX, env Envelope) error {
	return h.showRules(ctx, tx, env, 0)
}

// adminParticipants renders the paginated participant list.
func (h *Hub) adminParticipants(ctx context.Context, tx repository.DBTX, env Envelope, gameID int64) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id, u.display_name, COALESCE(u.username,''), u.telegram_id, p.status, p.gift_ready, COALESCE(p.registered_at,0)
		FROM participants p JOIN users u ON u.id=p.user_id
		WHERE p.game_id=? ORDER BY p.registered_at, p.id LIMIT 10`, gameID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var b strings.Builder
	b.WriteString("<b>Участники</b>\n\n")
	for rows.Next() {
		var id int64
		var name, username, status string
		var tgID int64
		var ready int
		var regAt int64
		if err := rows.Scan(&id, &name, &username, &tgID, &status, &ready, &regAt); err != nil {
			return err
		}
		line := escapeErr(name)
		if username != "" {
			line += " (@" + escapeErr(username) + ")"
		}
		fmt.Fprintf(&b, "%s — %s", line, participantStatusLabel(domain.ParticipantStatus(status)))
		if ready == 1 {
			b.WriteString(", подарок готов")
		}
		fmt.Fprintf(&b, "\n")
	}
	kb := telegram.InlineKeyboard{{{Text: h.bundle.Get().Button("back"), Data: "adm:dashboard"}}}
	return h.RenderText(ctx, env.ChatID, b.String(), kb)
}

func participantStatusLabel(s domain.ParticipantStatus) string {
	switch s {
	case domain.PartRegistered:
		return "участвует"
	case domain.PartWithdrawn:
		return "отказался"
	case domain.PartExcluded:
		return "исключён"
	}
	return string(s)
}

// startDraw shows the draw confirmation.
func (h *Hub) startDraw(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	fp, err := h.drawSvc.FingerprintOf(ctx, tx, g.ID)
	if err != nil {
		return err
	}
	if fp.ParticipantCount < 3 {
		return h.RenderText(ctx, env.ChatID, "Нужно минимум три участника.", nil)
	}
	wishes, _ := h.countWishes(ctx, tx, g.ID)
	var b strings.Builder
	fmt.Fprintf(&b, "Провести жеребёвку?\n\nУчастников: %d.\nПожелания указали: %d.\n", fp.ParticipantCount, wishes)
	if g.GiftDeadline != 0 {
		fmt.Fprintf(&b, "Вручение до %s.\n", h.formatDate(g.GiftDeadline, g.Timezone))
	}
	b.WriteString("\nСостав участников станет неизменным.")
	if g.Status == domain.StatusRegistration {
		b.WriteString(" Регистрация закроется досрочно.")
	}
	kb := telegram.InlineKeyboard{{{Text: h.bundle.Get().Button("confirm"), Data: "adm:draw_confirm"}}}
	// Stash the fingerprint for the confirm step.
	if err := h.sessions.SetTxf(ctx, tx, userID, sessionAdminDrawConfirm, "draw:"+fmt.Sprint(fp.GameID)+":"+fp.Status+":"+fmt.Sprint(fp.RosterVersion)+":"+fmt.Sprint(fp.ConstraintVersion)+":"+fmt.Sprint(fp.SettingsVersion)+":"+fmt.Sprint(fp.ParticipantCount), g.ID); err != nil {
		return err
	}
	return h.RenderText(ctx, env.ChatID, b.String(), kb)
}

// confirmDraw executes the confirmed draw.
func (h *Hub) confirmDraw(ctx context.Context, tx repository.DBTX, env Envelope, userID int64) error {
	sess, err := h.sessions.GetTx(ctx, tx, userID)
	if err != nil || sess.State != sessionAdminDrawConfirm || !strings.HasPrefix(sess.Payload, "draw:") {
		return h.startDraw(ctx, tx, env, userID)
	}
	parts := strings.Split(strings.TrimPrefix(sess.Payload, "draw:"), ":")
	if len(parts) != 6 {
		return h.startDraw(ctx, tx, env, userID)
	}
	var gameID int64
	var rv, cv, sv int64
	var count int
	fmt.Sscanf(parts[0], "%d", &gameID)
	fmt.Sscanf(parts[2], "%d", &rv)
	fmt.Sscanf(parts[3], "%d", &cv)
	fmt.Sscanf(parts[4], "%d", &sv)
	fmt.Sscanf(parts[5], "%d", &count)
	out, err := h.drawSvc.StartGame(ctx, tx, draw2.Fingerprint{
		GameID: gameID, Status: parts[1],
		RosterVersion: rv, ConstraintVersion: cv, SettingsVersion: sv, ParticipantCount: count,
	})
	if err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	_ = session.ClearTxf(ctx, tx, userID)
	switch out.Result {
	case "OK":
		return h.RenderText(ctx, env.ChatID, fmt.Sprintf("Жеребёвка завершена. Назначений: %d.", out.Assignments), nil)
	case "INFEASIBLE":
		return h.RenderText(ctx, env.ChatID, "Не удалось подобрать распределение. Обратись к суперадминистратору.", nil)
	case "SEARCH_LIMIT":
		return h.RenderText(ctx, env.ChatID, "Поиск не завершился за отведённое время. Попробуй позже.", nil)
	}
	return h.RenderText(ctx, env.ChatID, "Жеребёвка отменена.", nil)
}

// countWishes counts registered participants with a wishlist.
func (h *Hub) countWishes(ctx context.Context, tx repository.DBTX, gameID int64) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM participants p
		WHERE p.game_id=? AND p.status=? AND EXISTS (
			SELECT 1 FROM wishlist_revisions w WHERE w.participant_id=p.id AND w.content <> '')`,
		gameID, domain.PartRegistered).Scan(&n)
	return n, err
}

// formatDate renders a timestamp via the trusted bundle helper.
func (h *Hub) formatDate(ts int64, tz string) string {
	b := h.bundle.Get()
	out, err := b.Render("util.date", messages.DateDTO{Ts: ts, Tz: tz})
	if err != nil {
		return ""
	}
	return out
}

// adminCallback dispatches admin keyboard presses.
func (h *Hub) adminCallback(ctx context.Context, tx repository.DBTX, env Envelope, userID int64, data string) error {
	switch data {
	case "adm:dashboard":
		return h.adminDashboard(ctx, tx, env)
	case "adm:create_game":
		if _, err := h.gameSvc.CreateGame(ctx, tx, env.From.ID, ""); err != nil {
			return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
		}
		return h.adminDashboard(ctx, tx, env)
	case "adm:settings":
		return h.adminSettings(ctx, tx, env)
	case "adm:participants":
		g, err := h.currentGame(ctx, tx)
		if err != nil {
			return nil
		}
		return h.adminParticipants(ctx, tx, env, g.ID)
	case "adm:open_registration":
		g, err := h.currentGame(ctx, tx)
		if err != nil {
			return nil
		}
		if err := h.gameSvc.OpenRegistration(ctx, tx, env.From.ID); err != nil {
			return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
		}
		_ = g
		return h.adminDashboard(ctx, tx, env)
	case "adm:close_registration":
		if err := h.gameSvc.CloseRegistration(ctx, tx, env.From.ID); err != nil {
			return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
		}
		return h.adminDashboard(ctx, tx, env)
	case "adm:extend_registration":
		if err := h.sessions.SetTxf(ctx, tx, userID, session.StateAdminAwaitingRegDeadline, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь дедлайн регистрации: DD.MM.YYYY HH:MM или длительность (30m, 12h, 3d).", nil)
	case "adm:start_game":
		return h.startDraw(ctx, tx, env, userID)
	case "adm:draw_confirm":
		return h.confirmDraw(ctx, tx, env, userID)
	case "adm:broadcast":
		if err := h.sessions.SetTxf(ctx, tx, userID, sessionAdminBroadcast, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь текст объявления одним сообщением.", nil)
	case "adm:broadcast_confirm":
		return h.broadcastConfirm(ctx, tx, env, userID)
	case "adm:kick":
		if err := h.sessions.SetTxf(ctx, tx, userID, sessionAdminKick, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь Telegram ID участника для исключения.", nil)
	case "adm:set_reg_deadline":
		if err := h.sessions.SetTxf(ctx, tx, userID, session.StateAdminAwaitingRegDeadline, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь дедлайн регистрации: DD.MM.YYYY HH:MM или длительность (30m, 12h, 3d).", nil)
	case "adm:set_gift_deadline":
		if err := h.sessions.SetTxf(ctx, tx, userID, session.StateAdminAwaitingGiftDeadline, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь дедлайн вручения подарков: DD.MM.YYYY HH:MM или длительность (30m, 12h, 3d).", nil)
	case "adm:set_budget":
		if err := h.sessions.SetTxf(ctx, tx, userID, session.StateAdminAwaitingBudget, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь бюджет одним сообщением.", nil)
	case "adm:set_rules":
		if err := h.sessions.SetTxf(ctx, tx, userID, session.StateAdminAwaitingRules, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь правила игры одним сообщением.", nil)
	case "adm:set_timezone":
		if err := h.sessions.SetTxf(ctx, tx, userID, session.StateAdminAwaitingTimezone, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь IANA-имя часового пояса (например Europe/Moscow).", nil)
	case "adm:delivery":
		return h.adminDelivery(ctx, tx, env)
	case "adm:retry_notifications":
		return h.adminRetry(ctx, tx, env)
	case "adm:finish_game":
		if err := h.giftSvc.FinishGame(ctx, tx, env.From.ID); err != nil {
			return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
		}
		return h.adminDashboard(ctx, tx, env)
	case "adm:cancel_game":
		if err := h.giftSvc.CancelGame(ctx, tx, h.currentGameID(ctx, tx)); err != nil {
			return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
		}
		return h.adminDashboard(ctx, tx, env)
	case "adm:reload_templates":
		return h.reloadTemplates(ctx, tx, env)
	}
	return nil
}

func (h *Hub) currentGameID(ctx context.Context, tx repository.DBTX) int64 {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return 0
	}
	return g.ID
}

// adminSettings renders settings with input-session buttons.
func (h *Hub) adminSettings(ctx context.Context, tx repository.DBTX, env Envelope) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<b>Настройки</b>\n\nНазвание: %s\n", escapeErr(g.Title))
	if g.RegistrationDeadline != 0 {
		fmt.Fprintf(&b, "Регистрация до %s.\n", h.formatDate(g.RegistrationDeadline, g.Timezone))
	}
	if g.GiftDeadline != 0 {
		fmt.Fprintf(&b, "Вручение до %s.\n", h.formatDate(g.GiftDeadline, g.Timezone))
	}
	fmt.Fprintf(&b, "Часовой пояс: %s\n", escapeErr(g.Timezone))
	if g.Budget != "" {
		fmt.Fprintf(&b, "Бюджет: %s\n", escapeErr(g.Budget))
	}
	if g.Rules != "" {
		fmt.Fprintf(&b, "Правила: %s\n", escapeErr(g.Rules))
	}
	b.WriteString("\nИзменить: ")
	kb := telegram.InlineKeyboard{
		{{Text: "Дедлайн регистрации", Data: "adm:set_reg_deadline"}, {Text: "Дедлайн вручения", Data: "adm:set_gift_deadline"}},
		{{Text: "Бюджет", Data: "adm:set_budget"}, {Text: "Правила", Data: "adm:set_rules"}},
		{{Text: "Часовой пояс", Data: "adm:set_timezone"}, {Text: h.bundle.Get().Button("back"), Data: "adm:dashboard"}},
	}
	return h.RenderText(ctx, env.ChatID, b.String(), kb)
}

// adminDelivery shows aggregate delivery counts.
func (h *Hub) adminDelivery(ctx context.Context, tx repository.DBTX, env Envelope) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	var pending, failed, sent int
	_ = tx.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(status='PENDING'),0), COALESCE(SUM(status='FAILED'),0), COALESCE(SUM(status='SENT'),0)
		FROM notifications WHERE game_id=?`, g.ID).Scan(&pending, &failed, &sent)
	b := fmt.Sprintf("Доставка: в очереди %d, доставлено %d, ошибок %d.", pending, sent, failed)
	kb := telegram.InlineKeyboard{{{Text: "Повторить неудачные", Data: "adm:retry_notifications"}}}
	return h.RenderText(ctx, env.ChatID, b, kb)
}

// adminRetry requeues failed notifications for the current game.
func (h *Hub) adminRetry(ctx context.Context, tx repository.DBTX, env Envelope) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE notifications SET status='PENDING', next_attempt_at=NULL, updated_at=strftime('%s','now')*1000
		WHERE game_id=? AND status='FAILED'`, g.ID); err != nil {
		return err
	}
	return h.RenderText(ctx, env.ChatID, "Повторная отправка поставлена в очередь.", nil)
}

// reloadTemplates swaps the template bundle atomically.
func (h *Hub) reloadTemplates(ctx context.Context, tx repository.DBTX, env Envelope) error {
	bundle, err := messages.Load(h.tplDir)
	if err != nil {
		return h.RenderText(ctx, env.ChatID, "Шаблоны не прошли проверку, прежние сохранены.", nil)
	}
	h.bundle.Swap(bundle)
	bundlePtr = bundle
	return h.RenderText(ctx, env.ChatID, "Шаблоны перезагружены.", nil)
}

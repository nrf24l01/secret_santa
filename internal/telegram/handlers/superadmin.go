package handlers

import (
	"context"
	"fmt"
	"strings"

	"santa/internal/domain"
	"santa/internal/repository"
	"santa/internal/service/rules"
	"santa/internal/session"
	"santa/internal/telegram"
)

// rules2 is an alias used in saveDirection error handling.
type rules2 = rules.Service

// adminCommand dispatches admin slash commands.
func (h *Hub) adminCommand(ctx context.Context, tx repository.DBTX, env Envelope, userID int64, cmd string) error {
	switch cmd {
	case "/admin":
		return h.adminDashboard(ctx, tx, env)
	case "/create_game":
		if _, err := h.gameSvc.CreateGame(ctx, tx, env.From.ID, ""); err != nil {
			return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
		}
		return h.adminDashboard(ctx, tx, env)
	case "/settings":
		return h.adminSettings(ctx, tx, env)
	case "/open_registration":
		if err := h.gameSvc.OpenRegistration(ctx, tx, env.From.ID); err != nil {
			return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
		}
		return h.adminDashboard(ctx, tx, env)
	case "/close_registration":
		if err := h.gameSvc.CloseRegistration(ctx, tx, env.From.ID); err != nil {
			return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
		}
		return h.adminDashboard(ctx, tx, env)
	case "/extend_registration":
		if err := h.sessions.SetTxf(ctx, tx, userID, session.StateAdminAwaitingRegDeadline, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь дедлайн регистрации: DD.MM.YYYY HH:MM или длительность (30m, 12h, 3d).", nil)
	case "/users":
		g, err := h.currentGame(ctx, tx)
		if err != nil {
			return nil
		}
		return h.adminParticipants(ctx, tx, env, g.ID)
	case "/kick":
		if err := h.sessions.SetTxf(ctx, tx, userID, sessionAdminKick, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь Telegram ID участника для исключения.", nil)
	case "/stats":
		return h.adminDelivery(ctx, tx, env)
	case "/start_game":
		return h.startDraw(ctx, tx, env, userID)
	case "/broadcast":
		if err := h.sessions.SetTxf(ctx, tx, userID, sessionAdminBroadcast, "", 0); err != nil {
			return err
		}
		return h.RenderText(ctx, env.ChatID, "Отправь текст объявления одним сообщением.", nil)
	case "/retry_notifications":
		return h.adminRetry(ctx, tx, env)
	case "/reload_templates":
		return h.reloadTemplates(ctx, tx, env)
	case "/finish_game":
		if err := h.giftSvc.FinishGame(ctx, tx, env.From.ID); err != nil {
			return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
		}
		return h.adminDashboard(ctx, tx, env)
	case "/cancel_game":
		if err := h.giftSvc.CancelGame(ctx, tx, env.From.ID, h.currentGameID(ctx, tx)); err != nil {
			return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
		}
		return h.adminDashboard(ctx, tx, env)
	}
	return nil
}

// superAdminCommand dispatches super-admin slash commands.
func (h *Hub) superAdminCommand(ctx context.Context, tx repository.DBTX, env Envelope, userID int64, cmd string) error {
	switch cmd {
	case "/superadmin":
		return h.superAdminDashboard(ctx, tx, env)
	case "/assignment_rules":
		return h.rulePicker(ctx, tx, env)
	case "/check_assignment_rules":
		return h.checkRules(ctx, tx, env)
	}
	return nil
}

// superAdminDashboard renders the super-admin entry screen.
func (h *Hub) superAdminDashboard(ctx context.Context, tx repository.DBTX, env Envelope) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return h.Render(ctx, env.ChatID, "user.no_game", nil, nil)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<b>Ограничения распределения</b>\n\nИгра: %s\n", escapeErr(g.Title))
	if g.Status == domain.StatusActive {
		b.WriteString("Ограничения зафиксированы после жеребьёвки.\n")
	}
	kb := telegram.InlineKeyboard{
		{{Text: "Список участников", Data: "sadm:rules"}},
		{{Text: "Проверить распределение", Data: "sadm:check"}},
		{{Text: h.bundle.Get().Button("back"), Data: "adm:dashboard"}},
	}
	return h.RenderText(ctx, env.ChatID, b.String(), kb)
}

// rulePicker lists participants for rule selection (up to 10 per page).
func (h *Hub) rulePicker(ctx context.Context, tx repository.DBTX, env Envelope) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id, u.display_name, COALESCE(u.username,'')
		FROM participants p JOIN users u ON u.id=p.user_id
		WHERE p.game_id=? AND p.status=? ORDER BY u.display_name LIMIT 10`,
		g.ID, domain.PartRegistered)
	if err != nil {
		return err
	}
	defer rows.Close()
	var b strings.Builder
	b.WriteString("<b>Ограничения: выбери участника</b>\n\n")
	var kb telegram.InlineKeyboard
	for rows.Next() {
		var id int64
		var name, username string
		if err := rows.Scan(&id, &name, &username); err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s", escapeErr(name))
		if username != "" {
			fmt.Fprintf(&b, " (@%s)", escapeErr(username))
		}
		b.WriteString("\n")
		kb = append(kb, []telegram.Button{{Text: name, Data: fmt.Sprintf("sadm:rules:%d", id)}})
	}
	kb = append(kb, []telegram.Button{{Text: h.bundle.Get().Button("back"), Data: "sadm:dashboard"}})
	return h.RenderText(ctx, env.ChatID, b.String(), kb)
}

// participantRules renders one participant's restriction editor.
func (h *Hub) participantRules(ctx context.Context, tx repository.DBTX, env Envelope, participantID int64) error {
	r := h.rulesSvc.RulesFor(ctx, tx, participantID)
	var name, username string
	if err := tx.QueryRowContext(ctx, `
		SELECT u.display_name, COALESCE(u.username,'')
		FROM participants p JOIN users u ON u.id=p.user_id WHERE p.id=?`,
		participantID).Scan(&name, &username); err != nil {
		return nil
	}
	var outMembers, inMembers string
	if r.OutgoingMode == domain.ModeAllowlist {
		outMembers = h.memberNames(ctx, tx, r.OutgoingMembers)
	} else {
		outMembers = "все участники"
	}
	if r.IncomingMode == domain.ModeAllowlist {
		inMembers = h.memberNames(ctx, tx, r.IncomingMembers)
	} else {
		inMembers = "все участники"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Ограничения: %s", escapeErr(name))
	if username != "" {
		fmt.Fprintf(&b, " (@%s)", escapeErr(username))
	}
	fmt.Fprintf(&b, "\n\nКому может дарить: %s\nКто может дарить ему: %s\n", escapeErr(outMembers), escapeErr(inMembers))
	kb := telegram.InlineKeyboard{
		{{Text: "Кому может дарить", Data: fmt.Sprintf("sadm:out:%d", participantID)}},
		{{Text: "Кто может дарить", Data: fmt.Sprintf("sadm:in:%d", participantID)}},
		{{Text: "Проверить распределение", Data: "sadm:check"}},
		{{Text: h.bundle.Get().Button("back"), Data: "sadm:rules"}},
	}
	return h.RenderText(ctx, env.ChatID, b.String(), kb)
}

// memberNames resolves participant IDs to escaped display names.
func (h *Hub) memberNames(ctx context.Context, tx repository.DBTX, ids []int64) string {
	var names []string
	for _, id := range ids {
		var name string
		if err := tx.QueryRowContext(ctx, `
			SELECT u.display_name FROM participants p JOIN users u ON u.id=p.user_id WHERE p.id=?`, id).Scan(&name); err == nil {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "никто (пустой список)"
	}
	return strings.Join(names, ", ")
}

func dirShort(d domain.RuleDirection) string {
	if d == domain.DirectionOutgoing {
		return "o"
	}
	return "i"
}

func dirFromShort(s string) domain.RuleDirection {
	if s == "o" {
		return domain.DirectionOutgoing
	}
	return domain.DirectionIncoming
}

func memberListPayload(list []int64) string {
	var parts []string
	for _, v := range list {
		parts = append(parts, fmt.Sprint(v))
	}
	return strings.Join(parts, ",")
}

func parseMemberPayload(s string) []int64 {
	if s == "" {
		return nil
	}
	var out []int64
	for _, p := range strings.Split(s, ",") {
		var v int64
		fmt.Sscanf(p, "%d", &v)
		out = append(out, v)
	}
	return out
}

// checkRules runs the feasibility preview with safe diagnostics.
func (h *Hub) checkRules(ctx context.Context, tx repository.DBTX, env Envelope) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	res, diag, err := h.drawSvc.Preview(ctx, tx, g.ID)
	if err != nil {
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	var tpl string
	switch res {
	case "FEASIBLE":
		tpl = "superadmin.feasible"
	case "INFEASIBLE":
		tpl = "superadmin.infeasible"
	default:
		tpl = "superadmin.search_limit"
	}
	b := h.bundle.Get()
	text, err := b.Render(tpl, struct{}{})
	if err != nil {
		return err
	}
	if diag != "" {
		text += "\n\n" + diag
	}
	return h.RenderText(ctx, env.ChatID, text, nil)
}

// superAdminCallback dispatches super-admin keyboard presses.
func (h *Hub) superAdminCallback(ctx context.Context, tx repository.DBTX, env Envelope, userID int64, data string) error {
	parts := strings.Split(data, ":")
	switch parts[1] {
	case "dashboard":
		return h.superAdminDashboard(ctx, tx, env)
	case "rules":
		if len(parts) == 3 {
			return h.participantRules(ctx, tx, env, atoi64(parts[2]))
		}
		return h.rulePicker(ctx, tx, env)
	case "out":
		return h.directionEditor(ctx, tx, env, userID, atoi64(parts[2]), domain.DirectionOutgoing)
	case "in":
		return h.directionEditor(ctx, tx, env, userID, atoi64(parts[2]), domain.DirectionIncoming)
	case "toggle":
		if len(parts) == 5 {
			return h.toggleMember(ctx, tx, env, userID, atoi64(parts[2]), atoi64(parts[3]), dirFromShort(parts[4]))
		}
	case "save":
		if len(parts) == 4 {
			return h.saveDirection(ctx, tx, env, userID, atoi64(parts[2]), dirFromShort(parts[3]), false)
		}
	case "save_empty":
		if len(parts) == 4 {
			return h.saveDirection(ctx, tx, env, userID, atoi64(parts[2]), dirFromShort(parts[3]), true)
		}
	case "clear":
		if len(parts) == 4 {
			return h.clearDirection(ctx, tx, env, userID, atoi64(parts[2]), dirFromShort(parts[3]))
		}
	case "check":
		return h.checkRules(ctx, tx, env)
	}
	return nil
}

func atoi64(s string) int64 {
	var v int64
	fmt.Sscanf(s, "%d", &v)
	return v
}

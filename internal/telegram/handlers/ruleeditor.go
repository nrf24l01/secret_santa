package handlers

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"santa/internal/domain"
	"santa/internal/repository"
	"santa/internal/service/rules"
	"santa/internal/session"
	"santa/internal/telegram"
)

// Rule-edit session payload format: "owner|direction|version|csv-members".
// The draft lives in the session so selections survive page flips and are
// rendered until the explicit save; version enables stale-save rejection.
func ruleDraftPayload(ownerID int64, dir domain.RuleDirection, version int64, members []int64) string {
	return fmt.Sprintf("%d|%s|%d|%s", ownerID, dirShort(dir), version, memberListPayload(members))
}

func parseRuleDraft(payload string) (owner int64, dir domain.RuleDirection, version int64, members []int64, ok bool) {
	parts := strings.Split(payload, "|")
	if len(parts) != 4 {
		return 0, "", 0, nil, false
	}
	owner = atoi64(parts[0])
	dir = dirFromShort(parts[1])
	version = atoi64(parts[2])
	members = parseMemberPayload(parts[3])
	if owner == 0 || dir == "" {
		return 0, "", 0, nil, false
	}
	return owner, dir, version, members, true
}

// directionEditor renders the editor for one direction. Checkmarks show the
// session draft when present (multi-select across clicks), otherwise the
// persisted rules.
func (h *Hub) directionEditor(ctx context.Context, tx repository.DBTX, env Envelope, userID, ownerID int64, dir domain.RuleDirection) error {
	g, err := h.currentGame(ctx, tx)
	if err != nil {
		return nil
	}
	r := h.rulesSvc.RulesFor(ctx, tx, ownerID)
	members := map[int64]bool{}
	draftVersion := r.Version
	hasDraft := false
	if sess, serr := h.sessions.GetTx(ctx, tx, userID); serr == nil {
		if o, d, v, m, ok := parseRuleDraft(sess.Payload); ok && o == ownerID && d == dir {
			draftVersion = v
			hasDraft = true
			for _, mID := range m {
				members[mID] = true
			}
		}
	}
	if !hasDraft {
		// Capture the version at editor open so a concurrent edit by another
		// editor invalidates this session's save (stale-save detection).
		src := r.OutgoingMembers
		if dir == domain.DirectionIncoming {
			src = r.IncomingMembers
		}
		for _, mID := range src {
			members[mID] = true
		}
		if err := h.sessions.SetTxf(ctx, tx, userID, session.StateSuperadminEditRule,
			ruleDraftPayload(ownerID, dir, r.Version, src), 0); err != nil {
			return err
		}
	}
	var label string
	if dir == domain.DirectionOutgoing {
		label = "Кому может дарить"
	} else {
		label = "Кто может дарить ему"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<b>%s</b>\n\nОтметь участников, затем нажми «Подтвердить».\nПустой список запрещает всем дарить в этом направлении.\n", label)
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id, u.display_name FROM participants p JOIN users u ON u.id=p.user_id
		WHERE p.game_id=? AND p.status=? AND p.id<>? ORDER BY u.display_name`,
		g.ID, domain.PartRegistered, ownerID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var kb telegram.InlineKeyboard
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		mark := "☐"
		if members[id] {
			mark = "☑"
		}
		fmt.Fprintf(&b, "%s %s\n", mark, escapeErr(name))
		kb = append(kb, []telegram.Button{{Text: mark + " " + name, Data: fmt.Sprintf("sadm:toggle:%d:%d:%s", ownerID, id, dirShort(dir))}})
	}
	kb = append(kb,
		[]telegram.Button{{Text: "Разрешить всем (unrestricted)", Data: fmt.Sprintf("sadm:clear:%d:%s", ownerID, dirShort(dir))}},
		[]telegram.Button{{Text: h.bundle.Get().Button("confirm"), Data: fmt.Sprintf("sadm:save:%d:%s", ownerID, dirShort(dir))}},
		[]telegram.Button{{Text: h.bundle.Get().Button("back"), Data: fmt.Sprintf("sadm:rules:%d", ownerID)}},
	)
	_ = draftVersion
	return h.RenderText(ctx, env.ChatID, b.String(), kb)
}

// toggleMember flips one member in the draft list keyed by owner+direction.
func (h *Hub) toggleMember(ctx context.Context, tx repository.DBTX, env Envelope, userID, ownerID, memberID int64, dir domain.RuleDirection) error {
	members, version, err := h.ruleDraft(ctx, tx, userID, ownerID, dir)
	if err != nil {
		return err
	}
	set := map[int64]bool{}
	for _, m := range members {
		set[m] = true
	}
	if set[memberID] {
		delete(set, memberID)
	} else {
		set[memberID] = true
	}
	var list []int64
	for m := range set {
		list = append(list, m)
	}
	if err := h.sessions.SetTxf(ctx, tx, userID, session.StateSuperadminEditRule, ruleDraftPayload(ownerID, dir, version, list), 0); err != nil {
		return err
	}
	return h.directionEditor(ctx, tx, env, userID, ownerID, dir)
}

// ruleDraft returns the current draft members and the persisted constraint
// version. A draft is reused only when it matches owner+direction.
func (h *Hub) ruleDraft(ctx context.Context, tx repository.DBTX, userID, ownerID int64, dir domain.RuleDirection) ([]int64, int64, error) {
	r := h.rulesSvc.RulesFor(ctx, tx, ownerID)
	src := r.OutgoingMembers
	if dir == domain.DirectionIncoming {
		src = r.IncomingMembers
	}
	if sess, err := h.sessions.GetTx(ctx, tx, userID); err == nil {
		if o, d, v, m, ok := parseRuleDraft(sess.Payload); ok && o == ownerID && d == dir {
			return m, v, nil // the version captured when the draft was opened
		}
	}
	return src, r.Version, nil
}

// saveDirection commits the draft list for a direction. An empty selection
// requires an explicit confirmation step; a stale draft (constraint version
// changed since the editor was opened) is rejected and reloaded.
func (h *Hub) saveDirection(ctx context.Context, tx repository.DBTX, env Envelope, userID, ownerID int64, dir domain.RuleDirection, confirmedEmpty bool) error {
	draft, _, err := h.ruleDraft(ctx, tx, userID, ownerID, dir)
	if err != nil {
		return err
	}
	// Load the version captured when the draft was opened.
	openedVersion := h.ruleDraftVersion(ctx, tx, userID, ownerID, dir)
	mode := domain.ModeAllowlist
	if len(draft) == 0 && !confirmedEmpty {
		// C6: an empty selection is never silently saved as unrestricted —
		// ask for explicit confirmation of the "forbid everyone" list.
		kb := telegram.InlineKeyboard{
			{{Text: "Да, запретить всем", Data: fmt.Sprintf("sadm:save_empty:%d:%s", ownerID, dirShort(dir))}},
			{{Text: h.bundle.Get().Button("cancel"), Data: fmt.Sprintf("sadm:rules:%d", ownerID)}},
		}
		return h.RenderText(ctx, env.ChatID, "Пустой список означает, что никто не может дарить в этом направлении. Подтвердить?", kb)
	}
	if _, err := h.rulesSvc.SetDirection(ctx, tx, env.From.ID, ownerID, dir, mode, draft, openedVersion, confirmedEmpty && len(draft) == 0); err != nil {
		if errorsIs(err, rules.ErrStaleRules) {
			// Reload current values instead of overwriting newer edits.
			_ = session.ClearTxf(ctx, tx, userID)
			return h.participantRules(ctx, tx, env, ownerID)
		}
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	_ = session.ClearTxf(ctx, tx, userID)
	return h.participantRules(ctx, tx, env, ownerID)
}

// ruleDraftVersion returns the constraint version captured with the draft
// (or the current version when no draft exists).
func (h *Hub) ruleDraftVersion(ctx context.Context, tx repository.DBTX, userID, ownerID int64, dir domain.RuleDirection) int64 {
	if sess, err := h.sessions.GetTx(ctx, tx, userID); err == nil {
		if o, d, v, _, ok := parseRuleDraft(sess.Payload); ok && o == ownerID && d == dir {
			return v
		}
	}
	r := h.rulesSvc.RulesFor(ctx, tx, ownerID)
	return r.Version
}

// clearDirection switches the direction to unrestricted and clears the draft.
func (h *Hub) clearDirection(ctx context.Context, tx repository.DBTX, env Envelope, userID, ownerID int64, dir domain.RuleDirection) error {
	r := h.rulesSvc.RulesFor(ctx, tx, ownerID)
	if _, err := h.rulesSvc.SetDirection(ctx, tx, env.From.ID, ownerID, dir, domain.ModeUnrestricted, nil, r.Version, false); err != nil {
		if errorsIs(err, rules.ErrStaleRules) {
			_ = session.ClearTxf(ctx, tx, userID)
			return h.participantRules(ctx, tx, env, ownerID)
		}
		return h.RenderText(ctx, env.ChatID, escapeErr(err.Error()), nil)
	}
	_ = session.ClearTxf(ctx, tx, userID)
	return h.participantRules(ctx, tx, env, ownerID)
}

func errorsIs(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

var _ = strconv.Itoa

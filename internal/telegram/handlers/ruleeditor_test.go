package handlers

import (
	"strings"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/domain"
	"santa/internal/service/rules"
)

func seedRulesGame(t *testing.T, d *db.DB, clk *clock.Fake, n int) (owner int64, others []int64) {
	t.Helper()
	now := clk.Now().Add(48 * time.Hour).UnixMilli()
	res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','REGISTRATION','UTC',?, ?,1,1)`, now, now+48*3600*1000)
	if err != nil {
		t.Fatal(err)
	}
	gameID, _ := res.LastInsertId()
	for i := 0; i < n; i++ {
		var uid int64
		if err := d.QueryRow(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, ?, 1, 1) RETURNING id`, 4000+i, "У"+string(rune('А'+i))).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		res, err := d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (?, ?, 'REGISTERED', 1)`, gameID, uid)
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := res.LastInsertId()
		if i == 0 {
			owner = pid
		} else {
			others = append(others, pid)
		}
	}
	return owner, others
}

// TestRuleEditorMultiSelectSave is the C5 regression: toggling two members
// in sequence must save both selections, not only the last one.
func TestRuleEditorMultiSelectSave(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	owner, others := seedRulesGame(t, d, clk, 3)
	super := int64(900)
	// Open the editor, toggle member 1, then member 2, then save.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:rules:" + fmtID(owner), From: User{ID: super}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:out:" + fmtID(owner), From: User{ID: super}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:toggle:" + fmtID(owner) + ":" + fmtID(others[0]) + ":o", From: User{ID: super}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:toggle:" + fmtID(owner) + ":" + fmtID(others[1]) + ":o", From: User{ID: super}})
	// The editor must show both checked.
	if strings.Count(senderText(h.sender), "☑") < 2 {
		t.Errorf("editor draft must show two selected members:\n%s", senderText(h.sender))
	}
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:save:" + fmtID(owner) + ":o", From: User{ID: super}})
	m := h.rulesSvc.RulesFor(t.Context(), d.DB, owner)
	if m.OutgoingMode != domain.ModeAllowlist || len(m.OutgoingMembers) != 2 {
		t.Errorf("saved outgoing = %+v, want allowlist with 2 members", m)
	}
}

func fmtID(v int64) string {
	return fmtInt64(v)
}

func fmtInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

// TestRuleEditorEmptyListConfirmation is the C6 regression: an empty
// selection must ask for confirmation and then save an explicit ALLOWLIST,
// never silently become unrestricted.
func TestRuleEditorEmptyListConfirmation(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	owner, others := seedRulesGame(t, d, clk, 2)
	super := int64(900)
	// Restrict outgoing to others[0] first.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:out:" + fmtID(owner), From: User{ID: super}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:toggle:" + fmtID(owner) + ":" + fmtID(others[0]) + ":o", From: User{ID: super}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:save:" + fmtID(owner) + ":o", From: User{ID: super}})
	// Now deselect everything: toggle others[0] off, then save.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:out:" + fmtID(owner), From: User{ID: super}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:toggle:" + fmtID(owner) + ":" + fmtID(others[0]) + ":o", From: User{ID: super}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:save:" + fmtID(owner) + ":o", From: User{ID: super}})
	// First save click must show the confirmation, not save unrestricted.
	if !strings.Contains(senderText(h.sender), "запретить всем") {
		t.Errorf("empty selection must require confirmation, got:\n%s", senderText(h.sender))
	}
	m := h.rulesSvc.RulesFor(t.Context(), d.DB, owner)
	if m.OutgoingMode != domain.ModeAllowlist {
		t.Fatalf("mode must remain allowlist before confirmation, got %+v", m)
	}
	// Confirm: explicit empty allowlist saved.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:save_empty:" + fmtID(owner) + ":o", From: User{ID: super}})
	m = h.rulesSvc.RulesFor(t.Context(), d.DB, owner)
	if m.OutgoingMode != domain.ModeAllowlist || len(m.OutgoingMembers) != 0 {
		t.Errorf("after confirmation outgoing = %+v, want explicit empty allowlist", m)
	}
}

// TestRuleEditorStaleSaveRejected is the I3 regression: a draft opened
// before another edit must be rejected on save (version captured at open).
func TestRuleEditorStaleSaveRejected(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	owner, others := seedRulesGame(t, d, clk, 3)
	super := int64(900)
	// Open the outgoing editor (draft version captured), toggle member 0.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:out:" + fmtID(owner), From: User{ID: super}})
	h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:toggle:" + fmtID(owner) + ":" + fmtID(others[0]) + ":o", From: User{ID: super}})
	// Meanwhile the constraint version changes (another editor saves).
	r := h.rulesSvc.RulesFor(t.Context(), d.DB, owner)
	tx, err2 := d.BeginTx(t.Context(), nil)
	if err2 != nil {
		t.Fatal(err2)
	}
	if _, err := h.rulesSvc.SetDirection(t.Context(), tx, 900, owner, domain.DirectionIncoming, domain.ModeAllowlist, []int64{others[1]}, r.Version, false); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// The stale draft save must be rejected and the current rules reloaded.
	err := h.HandleEnvelope(t.Context(), Envelope{ChatID: super, Type: "callback", CallbackData: "sadm:save:" + fmtID(owner) + ":o", From: User{ID: super}})
	if err != nil {
		t.Fatalf("stale save must be handled gracefully, got error: %v", err)
	}
	m := h.rulesSvc.RulesFor(t.Context(), d.DB, owner)
	if m.OutgoingMode != domain.ModeUnrestricted {
		t.Errorf("stale draft must not be applied: outgoing = %+v", m)
	}
	_ = rules.ErrStaleRules
}

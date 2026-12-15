package handlers

import (
	"errors"
	"strings"
	"testing"

	"santa/internal/telegram"
)

// TestExcludedUserStartDoesNotStall is the C4 regression: rendering the
// closed-registration screen for an excluded user must succeed (the template
// exists), and unknown-template failures must be classified permanent so the
// poller can acknowledge them.
func TestExcludedUserStartDoesNotStall(t *testing.T) {
	h, d, clk, _ := newHarness(t)
	gameID := seedRegGame(t, d, clk)
	seedUser(t, d, 777)
	// Register then administratively exclude the participant.
	h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "callback", CallbackData: "reg:join", From: User{ID: 777, DisplayName: "Иван"}})
	if err := h.HandleEnvelope(t.Context(), Envelope{ChatID: 500, Type: "callback", CallbackData: "adm:participants", From: User{ID: 500}}); err != nil {
		t.Fatal(err)
	}
	// Exclude directly through the service on a fresh transaction.
	if err := h.HandleEnvelope(t.Context(), Envelope{ChatID: 500, Type: "message", Text: "/kick", From: User{ID: 500}}); err != nil {
		t.Fatal(err)
	}
	var tgID int64 = 777
	if err := h.HandleEnvelope(t.Context(), Envelope{ChatID: 500, Type: "message", Text: "777", From: User{ID: 500}}); err != nil {
		t.Fatal(err)
	}
	_ = tgID

	// The excluded user's /start must render the closed screen, not error.
	if err := h.HandleEnvelope(t.Context(), Envelope{ChatID: 777, Type: "message", Text: "/start", From: User{ID: 777, DisplayName: "Иван"}}); err != nil {
		t.Fatalf("excluded user /start returned error (poller would stall): %v", err)
	}
	if !strings.Contains(senderText(h.sender), "Регистрация закончилась") {
		t.Errorf("expected closed-registration screen, got: %s", senderText(h.sender))
	}
	_ = gameID
}

// TestPermanentErrorClassification checks the poller acknowledgement helper.
func TestPermanentErrorClassification(t *testing.T) {
	err := telegram.Permanent(errors.New("unknown template id \"x\""))
	if !errors.Is(err, telegram.ErrPermanent) {
		t.Fatal("Permanent must wrap ErrPermanent")
	}
}

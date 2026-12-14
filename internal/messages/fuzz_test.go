package messages

import (
	"os"
	"strings"
	"testing"
)

// fuzzCases are the spec's explicit template-safety inputs (section 20.1).
var fuzzCases = []string{
	"{{ .Token }}",
	"{{ . }}",
	`{{ printf "%v" . }}`,
	`{{ template "admin/dashboard" . }}`,
	"{{ call .Execute }}",
	"{{ call .Escape }}",
	"{{ escape .RecipientName }}{{ escape .Token }}",
	"<script>alert(1)</script>",
	"</pre><b>Injected</b>",
	"{{ range . }}{{ end }}",
	"{{ if .Token }}secret{{ end }}",
	"\x00\x01\x02",
	"emoji 👍 unicode ünïcödé",
	"multi\nline\r\nvalues",
	strings.Repeat("длинный ", 300),
}

// TestTemplateSafetyAllTemplates runs every fuzz case through every
// registered template with every fixture. Output must be literal, escaped,
// and must never execute or leak anything.
func TestTemplateSafetyAllTemplates(t *testing.T) {
	dir := fullManifestReal(t)
	b, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	for id, fixtures := range registryFixtures() {
		for _, fx := range fixtures {
			for _, tc := range fuzzCases {
				injected := injectStrings(fx, tc)
				out, err := b.Render(id, injected)
				if err != nil {
					t.Fatalf("template %s rejected input %q: %v", id, tc, err)
				}
				if strings.Contains(out, "SECRET") {
					t.Errorf("template %s executed payload with %q: %s", id, tc, out)
				}
				// Script tags must always be escaped in output.
				if strings.Contains(out, "<script>") {
					t.Errorf("template %s emitted unescaped <script> for %q", id, tc)
				}
			}
		}
	}
}

// fullManifestReal loads the actual repository template set.
func fullManifestReal(t *testing.T) string {
	t.Helper()
	for _, c := range []string{"../../templates", "../../../templates"} {
		if dirExists(c + "/manifest.yaml") {
			return c
		}
	}
	t.Skip("repository templates not reachable from this package")
	return ""
}

func dirExists(p string) bool {
	info, err := osStat(p)
	return err == nil && info.IsDir()
}

// injectStrings replaces every string field of a fixture with the fuzz case.
func injectStrings(fx any, s string) any {
	switch v := fx.(type) {
	case NoGameDTO:
		return v
	case InvitationDTO:
		v.Title, v.Budget = s, s
		return v
	case RegisteredDTO:
		return v
	case UserMenuDTO:
		v.Title, v.RecipientName, v.RecipientUsername, v.Budget = s, s, s, s
		return v
	case WaitingDTO:
		v.Title = s
		return v
	case FinishedDTO:
		v.Title, v.RecipientName = s, s
		return v
	case AssignmentDTO:
		v.RecipientName, v.RecipientUsername, v.Wishlist, v.Budget = s, s, s, s
		return v
	case WishlistCurrentDTO:
		v.Content = s
		return v
	case WishlistChangedDTO:
		v.RecipientName, v.Diff = s, s
		return v
	case WishlistAddedDTO:
		v.RecipientName, v.Wishes = s, s
		return v
	case WishlistRemovedDTO:
		v.RecipientName = s
		return v
	case WishlistResyncDTO:
		v.RecipientName, v.Wishes = s, s
		return v
	case ChatComposeDTO:
		v.RecipientName = s
		return v
	case ChatIncomingDTO:
		v.Text, v.SenderName = s, s
		return v
	case ChatHistoryDTO:
		v.Messages = []ChatHistoryItem{{Direction: "to", Text: s}}
		return v
	case ChatQueuedDTO, ChatSentDTO, ChatDeliveryFailedDTO:
		return v
	case RulesChangedDTO:
		v.Title, v.Budget, v.Rules = s, s, s
		return v
	case DeadlineChangedDTO:
		return v
	case RegistrationReminderDTO:
		return v
	case GiftReminderDTO:
		v.RecipientName = s
		return v
	case GameClosedDTO:
		v.Title = s
		return v
	case GameFinishedDTO:
		v.Title = s
		return v
	case GameCancelledDTO:
		v.Title = s
		return v
	case AdminParticipantDTO:
		v.Name, v.Username = s, s
		return v
	case DrawStatsDTO:
		return v
	case BroadcastDTO:
		v.Text = s
		return v
	case DateDTO:
		return v
	}
	return fx
}

func TestMalformedManifestRejected(t *testing.T) {
	dir := fullManifest(t, nil)
	// Break the manifest by duplicating a template entry with a bad path.
	content, _ := osReadFile(dir + "/manifest.yaml")
	bad := strings.Replace(string(content), "user.no_game: ru/user/no_game.tmpl", "user.no_game: ru/../../escape.tmpl", 1)
	osWriteFile(dir+"/manifest.yaml", bad)
	if _, err := Load(dir); err == nil {
		t.Error("traversal in manifest must be rejected")
	}
}

func TestDoubleEscapeNotApplied(t *testing.T) {
	b, err := Load(testTree(t))
	if err != nil {
		t.Fatal(err)
	}
	out, err := b.Render("chat.incoming_from_santa", ChatIncomingDTO{Text: "a & b < c"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "a &amp; b &lt; c") {
		t.Errorf("escape not applied: %s", out)
	}
	if strings.Contains(out, "&amp;amp;") {
		t.Errorf("double escape: %s", out)
	}
}

func osStat(p string) (os.FileInfo, error) {
	return os.Stat(p)
}

func osReadFile(p string) ([]byte, error) { return os.ReadFile(p) }

func osWriteFile(p, content string) error { return os.WriteFile(p, []byte(content), 0o644) }

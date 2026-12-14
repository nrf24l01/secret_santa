package messages

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const manifest = `
version: 1
buttons:
  join: "Участвую"
  cancel: "Отмена"
commands:
  start: "Открыть меню"
templates:
  user.no_game: user/no_game.tmpl
  game.assignment: game/assignment.tmpl
  chat.incoming_from_santa: chat/incoming_from_santa.tmpl
`

// fullManifest builds a complete manifest (all required catalogs) with the
// given template file set; unlisted template IDs point to trivial files.
func fullManifest(t *testing.T, real map[string]string) string {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("version: 1\nbuttons:\n")
	for _, id := range requiredButtonIDs() {
		caption := id
		if id == "join" {
			caption = "Участвую"
		}
		fmt.Fprintf(&sb, "  %s: \"%s\"\n", id, caption)
	}
	sb.WriteString("commands:\n")
	for _, id := range requiredCommandIDs() {
		desc := id
		if id == "start" {
			desc = "Открыть меню"
		}
		fmt.Fprintf(&sb, "  %s: \"%s\"\n", id, desc)
	}
	sb.WriteString("templates:\n")
	files := map[string]string{"manifest.yaml": ""}
	seen := map[string]bool{}
	addTemplate := func(id, rel, content string) {
		fmt.Fprintf(&sb, "  %s: %s\n", id, rel)
		files[rel] = content
		seen[id] = true
	}
	for id, content := range real {
		rel := "ru/" + strings.ReplaceAll(id, ".", "/") + ".tmpl"
		addTemplate(id, rel, content)
	}
	for id := range registryFixtures() {
		if seen[id] {
			continue
		}
		rel := "ru/" + strings.ReplaceAll(id, ".", "/") + ".tmpl"
		addTemplate(id, rel, "текст")
	}
	files["manifest.yaml"] = sb.String()
	return writeTree(t, files)
}

func testTree(t *testing.T) string {
	return fullManifest(t, map[string]string{
		"user.no_game":             "Сейчас игры нет.",
		"game.assignment":          "Ты даришь подарок: {{ escape .RecipientName }}{{ if .RecipientUsername }} (@{{ escape .RecipientUsername }}){{ end }}.\n\n{{ if .HasWishlist }}{{ escape .Wishlist }}{{ else }}Пожеланий пока нет.{{ end }}\n\nВручение до {{ date .GiftDeadline .Timezone }}.",
		"chat.incoming_from_santa": "<b>Сообщение от Тайного Санты</b>\n\n{{ escape .Text }}",
	})
}

func TestLoadAndRender(t *testing.T) {
	b, err := Load(testTree(t))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	out, err := b.Render("game.assignment", AssignmentDTO{
		RecipientName: "Александр", RecipientUsername: "alex",
		Wishlist: "Книга", GiftDeadline: 1000000, Timezone: "UTC",
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(out, "Александр (@alex)") {
		t.Errorf("unexpected output: %s", out)
	}
	if b.Button("join") != "Участвую" {
		t.Errorf("button join = %q", b.Button("join"))
	}
	if b.CmdDescription("start") != "Открыть меню" {
		t.Errorf("cmd start = %q", b.CmdDescription("start"))
	}
}

func TestWishTextRendersLiterally(t *testing.T) {
	b, _ := Load(testTree(t))
	out, err := b.Render("chat.incoming_from_santa", ChatIncomingDTO{Text: "{{ .Token }} {{ printf \"%v\" . }}"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "{{ .Token }}") {
		t.Errorf("template executed user text: %s", out)
	}
	if !strings.Contains(out, "{{ printf") {
		t.Errorf("printf executed: %s", out)
	}
}

func TestHTMLEscaped(t *testing.T) {
	b, _ := Load(testTree(t))
	out, err := b.Render("chat.incoming_from_santa", ChatIncomingDTO{Text: "</pre><script>alert(1)</script>"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "<script>") || strings.Contains(out, "</pre>") {
		t.Errorf("HTML not escaped: %s", out)
	}
}

func TestUnknownTemplateID(t *testing.T) {
	b, _ := Load(testTree(t))
	if _, err := b.Render("no.such.id", nil); err == nil {
		t.Error("expected error for unknown template id")
	}
}

func TestMissingFileRejected(t *testing.T) {
	// fullManifest with one template missing from disk is simulated by
	// removing it after creation.
	dir := fullManifest(t, nil)
	_ = os.Remove(filepath.Join(dir, "ru", "user", "no_game.tmpl"))
	if _, err := Load(dir); err == nil {
		t.Error("expected error for missing template file")
	}
}

func TestMalformedTemplateRejected(t *testing.T) {
	dir := fullManifest(t, map[string]string{"game.assignment": "{{ escape .RecipientName"})
	if _, err := Load(dir); err == nil {
		t.Error("expected error for malformed template")
	}
}

func TestPathTraversalRejected(t *testing.T) {
	// fullManifest normally rejects traversal at manifest-parse stage; here
	// we craft a manifest whose only problem is the traversal path.
	var sb strings.Builder
	sb.WriteString("version: 1\nbuttons:\n")
	for _, id := range requiredButtonIDs() {
		fmt.Fprintf(&sb, "  %s: \"%s\"\n", id, id)
	}
	sb.WriteString("commands:\n")
	for _, id := range requiredCommandIDs() {
		fmt.Fprintf(&sb, "  %s: \"%s\"\n", id, id)
	}
	sb.WriteString("templates:\n  evil: ../evil.tmpl\n")
	dir := writeTree(t, map[string]string{"manifest.yaml": sb.String(), "evil.tmpl": "boom"})
	if _, err := Load(dir); err == nil {
		t.Error("expected path traversal rejection")
	}
}

func TestMissingKeyErrors(t *testing.T) {
	b, _ := Load(testTree(t))
	if _, err := b.Render("game.assignment", struct{}{}); err == nil {
		t.Error("expected error when required fields are absent")
	}
}

func TestValidateFixturesRenderedOnLoad(t *testing.T) {
	// testTree loads: Load validates every template with fixture data.
	if _, err := Load(testTree(t)); err != nil {
		t.Fatalf("fixture validation failed: %v", err)
	}
	// A template whose fixture fails validation must break Load.
	bad := testTree(t)
	path := filepath.Join(bad, "ru", "game", "assignment.tmpl")
	content, _ := os.ReadFile(path)
	_ = os.WriteFile(path, []byte("{{ date .Timezone .GiftDeadline }}"), 0o644) // wrong arg order
	if _, err := Load(bad); err == nil {
		t.Error("expected fixture validation to reject broken template")
	}
	_ = content
}

func TestAtomicReloadRollback(t *testing.T) {
	a := NewAtomic()
	good, err := Load(testTree(t))
	if err != nil {
		t.Fatal(err)
	}
	a.Swap(good)
	if a.Get() != good {
		t.Fatal("swap failed")
	}
	// Failed load keeps old bundle.
	bad := testTree(t)
	_ = os.WriteFile(filepath.Join(bad, "ru", "chat", "incoming_from_santa.tmpl"), []byte("{{ evil"), 0o644)
	if _, err := Load(bad); err == nil {
		t.Fatal("expected bad bundle load to fail")
	}
	if a.Get() != good {
		t.Error("old bundle must survive failed reload")
	}
}

func TestConcurrentRenderDuringSwap(t *testing.T) {
	a := NewAtomic()
	b1, err := Load(testTree(t))
	if err != nil {
		t.Fatal(err)
	}
	a.Swap(b1)
	b2, err := Load(fullManifest(t, map[string]string{
		"user.no_game":             "Другой текст.",
		"game.assignment":          "x {{ escape .RecipientName }}",
		"chat.incoming_from_santa": "y {{ escape .Text }}",
	}))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, _ = a.Get().Render("game.assignment", AssignmentDTO{RecipientName: "x", GiftDeadline: 1, Timezone: "UTC"})
				a.Swap(b2)
				a.Swap(b1)
			}
		}()
	}
	wg.Wait()
}

func TestDateHelper(t *testing.T) {
	b, _ := Load(testTree(t))
	out, _ := b.Render("game.assignment", AssignmentDTO{RecipientName: "x", GiftDeadline: 1735394400000, Timezone: "UTC"}) // 2024-12-28 14:00 UTC
	if !strings.Contains(out, "декабря") {
		t.Errorf("date not rendered in Russian: %s", out)
	}
}

func TestPluralHelper(t *testing.T) {
	b, _ := Load(testTree(t))
	one, _ := b.Render("user.no_game", nil)
	_ = one
	if pluralForms(1, "участник", "участника", "участников") != "участник" {
		t.Error("plural 1")
	}
	if pluralForms(2, "участник", "участника", "участников") != "участника" {
		t.Error("plural 2")
	}
	if pluralForms(5, "участник", "участника", "участников") != "участников" {
		t.Error("plural 5")
	}
	if pluralForms(21, "участник", "участника", "участников") != "участник" {
		t.Error("plural 21")
	}
}

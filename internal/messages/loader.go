// Package messages owns trusted templates and safe rendering.
package messages

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

// Bundle is an immutable set of parsed templates plus catalogs.
type Bundle struct {
	version   int
	buttons   map[string]string
	commands  map[string]string
	templates map[string]*template.Template
	fixtures  map[string][]any
}

type manifestFile struct {
	Version   int               `yaml:"version"`
	Buttons   map[string]string `yaml:"buttons"`
	Commands  map[string]string `yaml:"commands"`
	Templates map[string]string `yaml:"templates"`
}

// Load parses the template directory and validates it against fixtures.
// All expected template IDs must be present.
func Load(dir string) (*Bundle, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.yaml"))
	if err != nil {
		return nil, fmt.Errorf("templates: read manifest: %w", err)
	}
	var m manifestFile
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("templates: manifest: %w", err)
	}
	if m.Version < 1 {
		return nil, fmt.Errorf("templates: manifest: missing version")
	}
	b := &Bundle{
		version:   m.Version,
		buttons:   m.Buttons,
		commands:  m.Commands,
		templates: make(map[string]*template.Template, len(m.Templates)),
		fixtures:  registryFixtures(),
	}
	// Buttons and command descriptions must be present for known IDs.
	for _, id := range requiredButtonIDs() {
		if _, ok := b.buttons[id]; !ok {
			return nil, fmt.Errorf("templates: manifest: missing button %q", id)
		}
	}
	for _, id := range requiredCommandIDs() {
		if _, ok := b.commands[id]; !ok {
			return nil, fmt.Errorf("templates: manifest: missing command description %q", id)
		}
	}
	for id, rel := range m.Templates {
		if err := checkRelPath(rel); err != nil {
			return nil, fmt.Errorf("templates: %s: %w", id, err)
		}
		path := filepath.Join(dir, rel)
		info, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("templates: %s: %w", id, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("templates: %s: symlinks are not allowed", id)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("templates: %s: %w", id, err)
		}
		tpl, err := template.New(id).Funcs(funcMap()).Option("missingkey=error").Parse(string(content))
		if err != nil {
			return nil, fmt.Errorf("templates: %s: parse: %w", id, err)
		}
		b.templates[id] = tpl
	}
	if err := b.validateFixtures(); err != nil {
		return nil, err
	}
	return b, nil
}

func checkRelPath(rel string) error {
	clean := filepath.Clean(rel)
	if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return fmt.Errorf("path traversal rejected")
	}
	return nil
}

func (b *Bundle) validateFixtures() error {
	for _, id := range requiredTemplateIDs {
		if _, ok := b.templates[id]; !ok {
			return fmt.Errorf("templates: required template %q is missing", id)
		}
	}
	for id, fixtures := range b.fixtures {
		for i, fx := range fixtures {
			if _, err := b.render(id, fx); err != nil {
				return fmt.Errorf("templates: %s: fixture %d: %w", id, i, err)
			}
		}
	}
	// Every fixture-listed template must exist.
	for id := range b.fixtures {
		if _, ok := b.templates[id]; !ok {
			return fmt.Errorf("templates: manifest: template %q required by registry is missing", id)
		}
	}
	return nil
}

// Render executes the template id with data through the fixed registry.
func (b *Bundle) Render(id string, data any) (string, error) {
	return b.render(id, data)
}

func (b *Bundle) render(id string, data any) (string, error) {
	tpl, ok := b.templates[id]
	if !ok {
		return "", fmt.Errorf("templates: unknown template id %q", id)
	}
	var sb strings.Builder
	if err := tpl.Execute(&sb, data); err != nil {
		return "", fmt.Errorf("templates: render %q: %w", id, err)
	}
	return sb.String(), nil
}

// Button returns the localized caption for a button key.
func (b *Bundle) Button(key string) string {
	return b.buttons[key]
}

// CmdDescription returns the localized description for a command ID.
func (b *Bundle) CmdDescription(id string) string {
	return b.commands[id]
}

// Buttons exposes the full caption catalog.
func (b *Bundle) Buttons() map[string]string { return b.buttons }

// Version returns the manifest version.
func (b *Bundle) Version() int { return b.version }

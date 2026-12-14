package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const valid = `
telegram:
  token: "SECRET-TOKEN"
  api_url: "https://api.example.org"
admins:
  - 100
  - 200
super_admins:
  - 300
  - 100
`

func TestLoadValid(t *testing.T) {
	cfg, err := Load(write(t, valid))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Telegram.Token != "SECRET-TOKEN" {
		t.Errorf("token = %q", cfg.Telegram.Token)
	}
	if cfg.Telegram.APIURL != "https://api.example.org" {
		t.Errorf("api_url = %q", cfg.Telegram.APIURL)
	}
}

func TestUnknownKeyRejected(t *testing.T) {
	_, err := Load(write(t, valid+"\nlog_level: debug\n"))
	if err == nil {
		t.Fatal("expected error for unknown key")
	}
	if !strings.Contains(err.Error(), "log_level") {
		t.Errorf("error should name the field: %v", err)
	}
}

func TestNonPositiveAdminRejected(t *testing.T) {
	for _, content := range []string{
		"telegram:\n  token: t\n  api_url: https://api.example.org\nadmins:\n  - 0\nsuper_admins:\n  - 5\n",
		"telegram:\n  token: t\n  api_url: https://api.example.org\nadmins:\n  - -3\nsuper_admins:\n  - 5\n",
		"telegram:\n  token: t\n  api_url: https://api.example.org\nadmins:\n  - 5\nsuper_admins:\n  - \"notanumber\"\n",
	} {
		_, err := Load(write(t, content))
		if err == nil {
			t.Fatalf("expected error for %q", content)
		}
	}
}

func TestMissingSuperAdminRejected(t *testing.T) {
	_, err := Load(write(t, "telegram:\n  token: t\n  api_url: https://api.example.org\n"))
	if err == nil {
		t.Fatal("expected error when super_admins missing")
	}
}

func TestTokenNeverInError(t *testing.T) {
	_, err := Load(write(t, "telegram:\n  token: SECRET-TOKEN\n  api_url: \"notaurl\"\n"))
	if err == nil {
		t.Fatal("expected error for bad api_url")
	}
	if strings.Contains(err.Error(), "SECRET-TOKEN") {
		t.Errorf("error leaks token: %v", err)
	}
}

func TestAPIURLValidation(t *testing.T) {
	bad := []string{
		"notaurl",
		"ftp://api.example.org",
		"https://user:pass@api.example.org",
		"https://api.example.org/path#frag",
		"https://api.example.org/path?query=1",
		"https:///nohost",
	}
	for _, u := range bad {
		_, err := Load(write(t, "telegram:\n  token: t\n  api_url: \""+u+"\"\nsuper_admins:\n  - 5\n"))
		if err == nil {
			t.Errorf("expected rejection of api_url %q", u)
		}
	}
}

func TestRoleDedup(t *testing.T) {
	cfg, err := Load(write(t, `
telegram:
  token: t
  api_url: https://api.example.org
admins:
  - 100
  - 200
  - 100
super_admins:
  - 100
  - 300
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Admins; len(got) != 2 || got[0] != 100 || got[1] != 200 {
		t.Errorf("admins = %v", got)
	}
	if got := cfg.SuperAdmins; len(got) != 2 || got[0] != 100 || got[1] != 300 {
		t.Errorf("super_admins = %v", got)
	}
}

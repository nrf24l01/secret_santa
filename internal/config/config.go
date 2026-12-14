// Package config loads the strict application configuration.
package config

import (
	"bytes"
	"fmt"
	"net/url"
	"os"

	"gopkg.in/yaml.v3"
)

// Telegram holds bot connection settings.
type Telegram struct {
	Token  string `yaml:"token"`
	APIURL string `yaml:"api_url"`
}

// Config is the full application configuration (spec section 3).
type Config struct {
	Telegram    Telegram `yaml:"telegram"`
	Admins      []int64  `yaml:"admins"`
	SuperAdmins []int64  `yaml:"super_admins"`
}

// Load reads and validates the YAML configuration at path.
// Errors identify the offending field without printing secrets.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: read: %w", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if err := validate(&cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func validate(cfg *Config) error {
	if cfg.Telegram.Token == "" {
		return fmt.Errorf("config: telegram.token must not be empty")
	}
	if err := validateAPIURL(cfg.Telegram.APIURL); err != nil {
		return fmt.Errorf("config: telegram.api_url: %w", err)
	}
	var err error
	if cfg.Admins, err = validateIDs(cfg.Admins, "admins"); err != nil {
		return err
	}
	if cfg.SuperAdmins, err = validateIDs(cfg.SuperAdmins, "super_admins"); err != nil {
		return err
	}
	if len(cfg.SuperAdmins) == 0 {
		return fmt.Errorf("config: super_admins: at least one super-admin is required")
	}
	return nil
}

func validateAPIURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("invalid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme must be http or https")
	}
	if u.Host == "" {
		return fmt.Errorf("host is required")
	}
	if u.User != nil {
		return fmt.Errorf("credentials are not allowed")
	}
	if u.Fragment != "" {
		return fmt.Errorf("fragment is not allowed")
	}
	if u.RawQuery != "" {
		return fmt.Errorf("query is not allowed")
	}
	return nil
}

func validateIDs(ids []int64, field string) ([]int64, error) {
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, fmt.Errorf("config: %s: IDs must be positive integers", field)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

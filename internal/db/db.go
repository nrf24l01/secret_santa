// Package db opens the SQLite database and applies embedded migrations.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	_ "modernc.org/sqlite"
	"github.com/pressly/goose/v3"

	"santa/migrations"
)

// DB wraps the sql.DB handle and remembers its path (used in tests).
type DB struct {
	*sql.DB
	path string
}

// Open opens path with WAL, foreign keys, and busy timeout, then applies
// embedded migrations. Log may be nil.
func Open(path string, log *slog.Logger) (*DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)", url.PathEscape(path))
	handle, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("database: open: %w", err)
	}
	// One connection serializes conflicting writes (spec section 13).
	handle.SetMaxOpenConns(1)
	handle.SetMaxIdleConns(1)
	started := nowMillis()
	if err := applyMigrations(handle); err != nil {
		handle.Close()
		return nil, err
	}
	if log != nil {
		log.Info("database.opened",
			slog.String("event", "database.opened"),
			slog.Int("schema_version", schemaVersion(handle)),
			slog.Int64("duration_ms", nowMillis()-started))
		log.Info("database.migrations.applied",
			slog.String("event", "database.migrations.applied"),
			slog.Int("schema_version", schemaVersion(handle)))
	}
	return &DB{DB: handle, path: path}, nil
}

func applyMigrations(handle *sql.DB) error {
	prov, err := goose.NewProvider(goose.DialectSQLite3, handle, migrations.FS)
	if err != nil {
		return fmt.Errorf("database: migrations provider: %w", err)
	}
	ctx := context.Background()
	if _, err := prov.Up(ctx); err != nil {
		return fmt.Errorf("database: migrations: %w", err)
	}
	return nil
}

func schemaVersion(handle *sql.DB) int {
	var v int
	_ = handle.QueryRow("SELECT COALESCE((SELECT MAX(version_id) FROM goose_db_version), 0)").Scan(&v)
	return v
}

// nowMillis is separated so it can be overridden in tests if needed.
var nowMillis = func() int64 { return time.Now().UnixMilli() }

// Package repository owns SQL access and the shared transaction boundary.
package repository

import (
	"context"
	"database/sql"
)

// DBTX is the transaction boundary handlers and services run inside.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

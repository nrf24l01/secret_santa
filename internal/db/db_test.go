package db

import (
	"path/filepath"
	"testing"
)

func openTemp(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "test.db"), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func TestMigrationsIdempotent(t *testing.T) {
	d := openTemp(t)
	// Reopen the same file; migration must be a no-op.
	d2, err := Open(d.path, nil)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	d2.Close()
}

func TestSingleNonTerminalGame(t *testing.T) {
	d := openTemp(t)
	ctx := t.Context()
	_, err := d.ExecContext(ctx, `INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','REGISTRATION','UTC',1,2,1,1)`)
	if err != nil {
		t.Fatalf("first game: %v", err)
	}
	_, err = d.ExecContext(ctx, `INSERT INTO games (title, status, timezone, created_at, updated_at) VALUES ('g2','WAITING','UTC',2,2)`)
	if err == nil {
		t.Fatal("expected second non-terminal game to be rejected")
	}
}

func TestForeignKeysOn(t *testing.T) {
	d := openTemp(t)
	_, err := d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (999, 999, 'REGISTERED', 1)`)
	if err == nil {
		t.Fatal("expected FK violation")
	}
}

func TestRuleMemberConstraints(t *testing.T) {
	d := openTemp(t)
	ctx := t.Context()
	seedGameParticipants(t, d)
	// Modes row required before members (FK).
	_, err := d.ExecContext(ctx, `INSERT INTO assignment_rule_members (game_id, participant_id, direction, allowed_participant_id) VALUES (1, 1, 'OUTGOING', 2)`)
	if err == nil {
		t.Fatal("expected FK violation: member without mode row")
	}
	_, err = d.ExecContext(ctx, `INSERT INTO assignment_rule_modes (game_id, participant_id, direction, mode, created_at, updated_at) VALUES (1, 1, 'OUTGOING', 'ALLOWLIST', 1, 1)`)
	if err != nil {
		t.Fatalf("mode insert: %v", err)
	}
	// Self restriction forbidden.
	_, err = d.ExecContext(ctx, `INSERT INTO assignment_rule_members (game_id, participant_id, direction, allowed_participant_id) VALUES (1, 1, 'OUTGOING', 1)`)
	if err == nil {
		t.Fatal("expected self-restriction to be rejected")
	}
	// Cross-game member forbidden.
	_, err = d.ExecContext(ctx, `INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (2, 1, 'REGISTERED', 3)`)
	if err == nil {
		t.Fatal("expected participant for non-terminal game 2 to conflict")
	}
}

func seedGameParticipants(t *testing.T, d *DB) {
	t.Helper()
	ctx := t.Context()
	_, err := d.ExecContext(ctx, `INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','REGISTRATION','UTC',1,2,1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 3; i++ {
		_, err = d.ExecContext(ctx, `INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, 'n', 1, 1)`, 1000+i)
		if err != nil {
			t.Fatal(err)
		}
		_, err = d.ExecContext(ctx, `INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (1, ?, 'REGISTERED', 1)`, i)
		if err != nil {
			t.Fatal(err)
		}
	}
}

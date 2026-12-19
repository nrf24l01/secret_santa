package db

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
	"santa/migrations"
)

func TestUpgradeActiveGameFromV4(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	provider, err := goose.NewProvider(goose.DialectSQLite3, old, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(t.Context(), 4); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`
		INSERT INTO games(id,title,status,timezone,gift_deadline,created_at,updated_at) VALUES(1,'Игра','ACTIVE','UTC',1999999999999,1,1);
		INSERT INTO users(id,telegram_id,display_name,created_at,updated_at) VALUES(1,21,'А',1,1),(2,22,'Б',1,1),(3,23,'В',1,1);
		INSERT INTO participants(id,game_id,user_id,status,updated_at) VALUES(1,1,1,'REGISTERED',1),(2,1,2,'REGISTERED',1),(3,1,3,'REGISTERED',1);
		INSERT INTO assignments(id,game_id,giver_id,receiver_id,created_at) VALUES(1,1,1,2,1),(2,1,2,3,1),(3,1,3,1,1);
		INSERT INTO chat_messages(id,assignment_id,sender_participant_id,recipient_participant_id,content,created_at) VALUES(1,1,1,2,'сообщение',1);
		INSERT INTO notifications(game_id,telegram_chat_id,type,template_id,payload,idempotency_key,reply_ref,next_attempt_at,created_at,updated_at)
			VALUES(1,22,'CHAT','chat.incoming_from_santa','{}','chat_1_1',1,1999999999000,1,1);
		INSERT INTO user_sessions(user_id,game_id,state,payload,expires_at,updated_at) VALUES(1,1,'AWAITING_CHAT_TO_SANTA','0|852',1999999999000,1)`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	d, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, query := range []string{
		`SELECT (SELECT COUNT(*) FROM participant_panels)=0`,
		`SELECT COUNT(*)=3 FROM assignments a JOIN games g ON a.game_id=g.id WHERE g.status='ACTIVE' AND a.receiver_id=a.giver_id%3+1`,
		`SELECT COUNT(*)=1 FROM notifications n JOIN chat_messages m ON n.reply_ref=m.id WHERE m.content='сообщение' AND n.status='PENDING' AND n.next_attempt_at=1999999999000`,
		`SELECT COUNT(*)=1 FROM user_sessions WHERE payload='0|852'`,
	} {
		var ok bool
		if err := d.QueryRow(query).Scan(&ok); err != nil || !ok {
			t.Fatalf("%s: %v", query, err)
		}
	}
}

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

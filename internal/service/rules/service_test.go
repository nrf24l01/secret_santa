package rules

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
	"santa/internal/domain"
)

func newSvc(t *testing.T) (*Service, *db.DB) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	clk := clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	return NewService(d.DB, clk, nil), d
}

func seedParticipants(t *testing.T, d *db.DB, status string) int64 {
	t.Helper()
	ctx := context.Background()
	var gameID int64
	err := d.QueryRowContext(ctx, `SELECT id FROM games WHERE status IN ('DRAFT','REGISTRATION','WAITING') LIMIT 1`).Scan(&gameID)
	if err != nil {
		res, err := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','REGISTRATION','UTC',1,2,1,1)`)
		if err != nil {
			t.Fatal(err)
		}
		gameID, _ = res.LastInsertId()
	}
	res, err := d.Exec(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, 'n', 1, 1)`, time.Now().UnixNano())
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := res.LastInsertId()
	res, err = d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (?, ?, ?, 1)`, gameID, uid, status)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := res.LastInsertId()
	return pid
}

func TestDirectionIndependence(t *testing.T) {
	svc, d := newSvc(t)
	ctx := context.Background()
	p1 := seedParticipants(t, d, "REGISTERED")
	p2 := seedParticipants(t, d, "REGISTERED")
	tx, _ := d.BeginTx(ctx, nil)
	ver, err := svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeAllowlist, []int64{p2}, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Incoming direction untouched.
	m := svc.RulesFor(ctx, d, p1)
	if m.IncomingMode != domain.ModeUnrestricted {
		t.Errorf("incoming mode = %v, want unrestricted", m.IncomingMode)
	}
	if m.OutgoingMode != domain.ModeAllowlist || len(m.OutgoingMembers) != 1 || m.OutgoingMembers[0] != p2 {
		t.Errorf("outgoing = %+v", m)
	}
	if ver != 1 {
		t.Errorf("version = %d, want 1", ver)
	}
}

func TestNoOpSaveDoesNotBumpVersion(t *testing.T) {
	svc, d := newSvc(t)
	ctx := context.Background()
	p1 := seedParticipants(t, d, "REGISTERED")
	p2 := seedParticipants(t, d, "REGISTERED")
	tx, _ := d.BeginTx(ctx, nil)
	v1, _ := svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeAllowlist, []int64{p2}, 0, false)
	_ = tx.Commit()
	tx, _ = d.BeginTx(ctx, nil)
	v2, err := svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeAllowlist, []int64{p2}, v1, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	if v2 != v1 {
		t.Errorf("no-op bumped version: %d → %d", v1, v2)
	}
}

func TestStaleRevisionRejected(t *testing.T) {
	svc, d := newSvc(t)
	ctx := context.Background()
	p1 := seedParticipants(t, d, "REGISTERED")
	p2 := seedParticipants(t, d, "REGISTERED")
	tx, _ := d.BeginTx(ctx, nil)
	v1, _ := svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeAllowlist, []int64{p2}, 0, false)
	_ = tx.Commit()
	// A second editor saves with the stale revision v1... wait: v1 is current.
	tx, _ = d.BeginTx(ctx, nil)
	v2, _ := svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeUnrestricted, nil, v1, false)
	_ = tx.Commit()
	// Third editor uses revision v1 (stale now).
	tx, _ = d.BeginTx(ctx, nil)
	_, err := svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeAllowlist, []int64{p2}, v1, false)
	if err == nil {
		t.Fatal("stale revision must be rejected")
	}
	_ = tx.Rollback()
	_ = v2
}

func TestFrozenAfterDraw(t *testing.T) {
	svc, d := newSvc(t)
	ctx := context.Background()
	p1 := seedParticipants(t, d, "REGISTERED")
	p2 := seedParticipants(t, d, "REGISTERED")
	_, _ = d.Exec(`UPDATE games SET status='ACTIVE' WHERE id=(SELECT game_id FROM participants WHERE id=?)`, p1)
	tx, _ := d.BeginTx(ctx, nil)
	if _, err := svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeAllowlist, []int64{p2}, 0, false); err == nil {
		t.Fatal("rule edits must be frozen after the draw")
	}
	_ = tx.Rollback()
}

func TestEmptyAllowlistDistinctFromUnrestricted(t *testing.T) {
	svc, d := newSvc(t)
	ctx := context.Background()
	p1 := seedParticipants(t, d, "REGISTERED")
	_ = seedParticipants(t, d, "REGISTERED")
	tx, _ := d.BeginTx(ctx, nil)
	_, err := svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeAllowlist, []int64{}, 0, true)
	if err == nil {
		t.Fatal("empty allowlist requires confirmation; the plain save must not accept it silently")
	}
	_ = tx.Rollback()
	// With confirmation flag it saves.
	tx, _ = d.BeginTx(ctx, nil)
	if _, err := svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeAllowlist, []int64{}, 0, true); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	m := svc.RulesFor(ctx, d, p1)
	if m.OutgoingMode != domain.ModeAllowlist || len(m.OutgoingMembers) != 0 {
		t.Errorf("empty allowlist = %+v", m)
	}
	// Clearing switches to unrestricted and removes member rows.
	tx, _ = d.BeginTx(ctx, nil)
	if _, err := svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeUnrestricted, nil, m.Version, false); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	m2 := svc.RulesFor(ctx, d, p1)
	if m2.OutgoingMode != domain.ModeUnrestricted {
		t.Errorf("after clear: %+v", m2)
	}
}

func TestNoNotificationsOnRuleChange(t *testing.T) {
	svc, d := newSvc(t)
	ctx := context.Background()
	p1 := seedParticipants(t, d, "REGISTERED")
	p2 := seedParticipants(t, d, "REGISTERED")
	tx, _ := d.BeginTx(ctx, nil)
	_, _ = svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeAllowlist, []int64{p2}, 0, false)
	_ = tx.Commit()
	var n int
	_ = d.QueryRow(`SELECT COUNT(*) FROM notifications`).Scan(&n)
	if n != 0 {
		t.Errorf("rule changes must not enqueue notifications, got %d", n)
	}
}

func TestAuditRecordWritten(t *testing.T) {
	svc, d := newSvc(t)
	ctx := context.Background()
	p1 := seedParticipants(t, d, "REGISTERED")
	p2 := seedParticipants(t, d, "REGISTERED")
	tx, _ := d.BeginTx(ctx, nil)
	_, _ = svc.SetDirection(ctx, tx, p1, domain.DirectionOutgoing, domain.ModeAllowlist, []int64{p2}, 0, false)
	_ = tx.Commit()
	var meta string
	if err := d.QueryRow(`SELECT metadata FROM audit_log WHERE action='assignment_rules.updated' LIMIT 1`).Scan(&meta); err != nil {
		t.Fatal("no audit record:", err)
	}
	// Audit metadata must not contain participant IDs (privacy).
	if containsInt(meta, p1) || containsInt(meta, p2) {
		t.Errorf("audit metadata leaks member IDs: %s", meta)
	}
}

func containsInt(s string, v int64) bool {
	return (s == fmtInt(v)) ||
		(len(s) > 0 && (startsWith(s, fmtInt(v)) || contains1(s, fmtInt(v))))
}

func startsWith(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }
func contains1(s, p string) bool {
	for i := 0; i+len(p) <= len(s); i++ {
		if s[i:i+len(p)] == p {
			return true
		}
	}
	return false
}

func fmtInt(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

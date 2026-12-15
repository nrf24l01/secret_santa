package chat

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"santa/internal/clock"
	"santa/internal/db"
)

// TestPhotoMessageRoundTrip: a photo with caption sent anonymously is stored
// with its Telegram file ID and enqueued with PhotoFileID so the worker
// delivers it as an image (SendPhoto), not as text.
func TestPhotoMessageRoundTrip(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	clk := clock.NewFake(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	svc := NewService(d.DB, clk, nil)
	ctx := context.Background()

	future := time.Now().Add(720 * time.Hour).UnixMilli()
	res, _ := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','ACTIVE','UTC',?, ?,1,1)`, future, future)
	gameID, _ := res.LastInsertId()
	var pids []int64
	for i := int64(0); i < 2; i++ {
		var uid int64
		if err := d.QueryRow(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, 'n', 1, 1) RETURNING id`, 2100+i).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		res, err := d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (?, ?, 'REGISTERED', 1)`, gameID, uid)
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := res.LastInsertId()
		pids = append(pids, pid)
	}
	if _, err := d.Exec(`INSERT INTO assignments (game_id, giver_id, receiver_id, created_at) VALUES (?,?,?,1)`, gameID, pids[0], pids[1]); err != nil {
		t.Fatal(err)
	}

	// A sends a photo with a caption to their recipient B.
	tx, _ := d.BeginTx(ctx, nil)
	msgID, err := svc.Send(ctx, tx, pids[0], "Вот что я думаю", TargetRecipient, "AgACAgIAAx-photo-id", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Stored with the file ID.
	var storedPhoto, content string
	if err := d.QueryRow(`SELECT photo_file_id, content FROM chat_messages WHERE id=?`, msgID).Scan(&storedPhoto, &content); err != nil {
		t.Fatal(err)
	}
	if storedPhoto != "AgACAgIAAx-photo-id" || content != "Вот что я думаю" {
		t.Errorf("stored photo=%q content=%q", storedPhoto, content)
	}
	// Notification carries the photo file ID.
	var payload string
	var notifPhoto string
	if err := d.QueryRow(`SELECT payload, photo_file_id FROM notifications WHERE type='CHAT'`).Scan(&payload, &notifPhoto); err != nil {
		t.Fatal(err)
	}
	if notifPhoto != "AgACAgIAAx-photo-id" {
		t.Errorf("notification photo_file_id = %q", notifPhoto)
	}
	if !strings.Contains(payload, "AgACAgIAAx-photo-id") {
		t.Errorf("payload missing photo id: %s", payload)
	}
	var dto struct {
		Text       string `json:"Text"`
		SenderName string `json:"SenderName"`
	}
	if err := json.Unmarshal([]byte(payload), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.SenderName != "" {
		t.Errorf("from_santa payload must not carry sender name: %s", payload)
	}
	_ = ctx
}

// TestPhotoOnlyMessage: an image with an empty caption is valid.
func TestPhotoOnlyMessage(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	clk := clock.NewFake(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	svc := NewService(d.DB, clk, nil)
	ctx := context.Background()

	future := time.Now().Add(720 * time.Hour).UnixMilli()
	res, _ := d.Exec(`INSERT INTO games (title, status, timezone, registration_deadline, gift_deadline, created_at, updated_at) VALUES ('g','ACTIVE','UTC',?, ?,1,1)`, future, future)
	gameID, _ := res.LastInsertId()
	var pids []int64
	for i := int64(0); i < 2; i++ {
		var uid int64
		if err := d.QueryRow(`INSERT INTO users (telegram_id, display_name, created_at, updated_at) VALUES (?, 'n', 1, 1) RETURNING id`, 2200+i).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		res, err := d.Exec(`INSERT INTO participants (game_id, user_id, status, updated_at) VALUES (?, ?, 'REGISTERED', 1)`, gameID, uid)
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := res.LastInsertId()
		pids = append(pids, pid)
	}
	if _, err := d.Exec(`INSERT INTO assignments (game_id, giver_id, receiver_id, created_at) VALUES (?,?,?,1)`, gameID, pids[0], pids[1]); err != nil {
		t.Fatal(err)
	}
	tx, _ := d.BeginTx(ctx, nil)
	if _, err := svc.Send(ctx, tx, pids[0], "", TargetRecipient, "AgAC-photo-only", 0, nil); err != nil {
		t.Fatalf("photo-only message must be accepted: %v", err)
	}
	_ = tx.Commit()
}

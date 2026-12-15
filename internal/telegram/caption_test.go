package telegram

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"santa/internal/db"
)

// TestPhotoCaptionExtracted is the caption regression: a Telegram photo
// message carries its caption in Message.Caption (not Text); the envelope
// must surface it so the chat handler can send the caption.
func TestPhotoCaptionExtracted(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "t.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var captured Envelope
	r := NewRouter(d.DB, func(_ context.Context, _ DBTX, env Envelope) error {
		captured = env
		return nil
	}, nil)

	u := rawUpdate(map[string]any{
		"update_id": 1,
		"message": map[string]any{
			"message_id": 5,
			"date":       1,
			"chat":       map[string]any{"id": 500, "type": "private"},
			"from":       map[string]any{"id": 777, "first_name": "Иван"},
			"photo": []any{
				map[string]any{"file_id": "small-id", "width": 90, "height": 90},
				map[string]any{"file_id": "big-id", "width": 1280, "height": 960},
			},
			"caption": "Вот какой подарок",
		},
	})
	if err := r.Handle(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	if captured.PhotoFileID != "big-id" {
		t.Errorf("PhotoFileID = %q, want largest variant", captured.PhotoFileID)
	}
	if captured.Caption != "Вот какой подарок" {
		t.Errorf("Caption = %q, want the photo caption", captured.Caption)
	}
	if captured.Text != "" {
		t.Errorf("Text = %q, want empty for photo messages", captured.Text)
	}
	_ = time.Now
}

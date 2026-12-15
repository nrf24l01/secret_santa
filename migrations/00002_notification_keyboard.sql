-- +goose Up

-- Inline keyboard attached to an outbound notification, stored as JSON
-- [[{"text":"...","data":"..."}]] so delivery preserves action buttons.
ALTER TABLE notifications ADD COLUMN keyboard TEXT NOT NULL DEFAULT '';

-- Internal delivery link for anonymous chat messages (chat_messages.id),
-- used to record per-message delivery state after the send completes.
ALTER TABLE notifications ADD COLUMN reply_ref INTEGER;

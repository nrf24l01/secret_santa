-- +goose Up

-- Optional photo attachment on anonymous chat messages, stored as the
-- Telegram file ID so the bot can re-send it without keeping file bytes.
ALTER TABLE chat_messages ADD COLUMN photo_file_id TEXT NOT NULL DEFAULT '';

-- Photo attachment carried by an outbound notification (Telegram file ID).
ALTER TABLE notifications ADD COLUMN photo_file_id TEXT NOT NULL DEFAULT '';

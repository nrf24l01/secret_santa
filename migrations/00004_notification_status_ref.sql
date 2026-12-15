-- +goose Up

-- Telegram message ID of the editable status line for anonymous chat
-- messages; the worker edits it on delivery outcome.
ALTER TABLE notifications ADD COLUMN status_msg_id INTEGER;

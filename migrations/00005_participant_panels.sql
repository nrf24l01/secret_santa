-- +goose Up
-- A UI bookmark only. Existing games, messages and delivery jobs stay intact.
CREATE TABLE participant_panels (
    chat_id        INTEGER PRIMARY KEY,
    message_id     INTEGER NOT NULL,
    participant_id INTEGER NOT NULL DEFAULT 0,
    side           TEXT NOT NULL DEFAULT '',
    focus          INTEGER NOT NULL DEFAULT 0,
    writing        INTEGER NOT NULL DEFAULT 0,
    reply_id       INTEGER NOT NULL DEFAULT 0,
    page           INTEGER NOT NULL DEFAULT 0
);

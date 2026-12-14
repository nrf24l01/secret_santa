-- +goose Up

-- Secret Santa initial schema (spec section 13).
-- Timestamps: UTC epoch milliseconds. Telegram IDs: int64.

CREATE TABLE users (
    id           INTEGER PRIMARY KEY,
    telegram_id  INTEGER NOT NULL UNIQUE,
    username     TEXT,
    display_name TEXT NOT NULL,
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
);

CREATE TABLE games (
    id                            INTEGER PRIMARY KEY,
    title                         TEXT    NOT NULL,
    status                        TEXT    NOT NULL CHECK (status IN ('DRAFT','REGISTRATION','WAITING','ACTIVE','FINISHED','CANCELLED')),
    timezone                      TEXT    NOT NULL DEFAULT 'UTC',
    registration_deadline         INTEGER,
    gift_deadline                 INTEGER,
    budget                        TEXT    NOT NULL DEFAULT '',
    rules                         TEXT    NOT NULL DEFAULT '',
    registration_schedule_version INTEGER NOT NULL DEFAULT 0,
    gift_schedule_version         INTEGER NOT NULL DEFAULT 0,
    constraint_version            INTEGER NOT NULL DEFAULT 0,
    roster_version                INTEGER NOT NULL DEFAULT 0,
    settings_version              INTEGER NOT NULL DEFAULT 0,
    created_by                    INTEGER,
    created_at                    INTEGER NOT NULL,
    updated_at                    INTEGER NOT NULL,
    started_at                    INTEGER,
    finished_at                   INTEGER,
    CHECK (gift_deadline IS NULL OR status NOT IN ('REGISTRATION','WAITING','ACTIVE','FINISHED') OR gift_deadline IS NOT NULL),
    CHECK (status IN ('DRAFT','CANCELLED') OR gift_deadline IS NOT NULL)
);

-- At most one non-terminal game.
CREATE UNIQUE INDEX games_one_nonterminal ON games ((1)) WHERE status IN ('DRAFT','REGISTRATION','WAITING','ACTIVE');

CREATE TABLE participants (
    id                 INTEGER PRIMARY KEY,
    game_id            INTEGER NOT NULL REFERENCES games(id),
    user_id            INTEGER NOT NULL REFERENCES users(id),
    status             TEXT    NOT NULL CHECK (status IN ('REGISTERED','WITHDRAWN','EXCLUDED')),
    gift_ready         INTEGER NOT NULL DEFAULT 0 CHECK (gift_ready IN (0,1)),
    gift_ready_at      INTEGER,
    registered_at      INTEGER,
    membership_version INTEGER NOT NULL DEFAULT 0,
    updated_at         INTEGER NOT NULL,
    UNIQUE (game_id, user_id)
);
CREATE INDEX idx_participants_game_status ON participants (game_id, status);
-- Parent key for composite foreign keys referencing participants(game_id, id).
CREATE UNIQUE INDEX idx_participants_game_id ON participants (game_id, id);

CREATE TABLE assignment_rule_modes (
    game_id        INTEGER NOT NULL,
    participant_id INTEGER NOT NULL,
    direction      TEXT    NOT NULL CHECK (direction IN ('INCOMING','OUTGOING')),
    mode           TEXT    NOT NULL CHECK (mode IN ('UNRESTRICTED','ALLOWLIST')),
    created_at     INTEGER NOT NULL,
    updated_at     INTEGER NOT NULL,
    FOREIGN KEY (game_id, participant_id) REFERENCES participants (game_id, id),
    UNIQUE (game_id, participant_id, direction)
);

CREATE TABLE assignment_rule_members (
    game_id                INTEGER NOT NULL,
    participant_id         INTEGER NOT NULL,
    direction              TEXT    NOT NULL CHECK (direction IN ('INCOMING','OUTGOING')),
    allowed_participant_id INTEGER NOT NULL,
    FOREIGN KEY (game_id, participant_id, direction) REFERENCES assignment_rule_modes (game_id, participant_id, direction),
    FOREIGN KEY (game_id, allowed_participant_id) REFERENCES participants (game_id, id),
    CHECK (participant_id <> allowed_participant_id),
    UNIQUE (game_id, participant_id, direction, allowed_participant_id)
);
CREATE INDEX idx_rule_members_allowed ON assignment_rule_members (game_id, allowed_participant_id, direction);

CREATE TABLE wishlist_revisions (
    id             INTEGER PRIMARY KEY,
    participant_id INTEGER NOT NULL REFERENCES participants(id),
    revision       INTEGER NOT NULL,
    content        TEXT    NOT NULL,
    created_at     INTEGER NOT NULL,
    UNIQUE (participant_id, revision)
);
CREATE INDEX idx_wishlist_latest ON wishlist_revisions (participant_id, revision DESC);

CREATE TABLE assignments (
    id                            INTEGER PRIMARY KEY,
    game_id                       INTEGER NOT NULL,
    giver_id                      INTEGER NOT NULL,
    receiver_id                   INTEGER NOT NULL,
    initial_wishlist_revision_id  INTEGER REFERENCES wishlist_revisions(id),
    created_at                    INTEGER NOT NULL,
    FOREIGN KEY (game_id, giver_id)    REFERENCES participants (game_id, id),
    FOREIGN KEY (game_id, receiver_id) REFERENCES participants (game_id, id),
    FOREIGN KEY (game_id) REFERENCES games(id),
    CHECK (giver_id <> receiver_id),
    UNIQUE (game_id, giver_id),
    UNIQUE (game_id, receiver_id)
);
CREATE INDEX idx_assignments_receiver ON assignments (game_id, receiver_id);

CREATE TABLE chat_messages (
    id                     INTEGER PRIMARY KEY,
    assignment_id          INTEGER NOT NULL REFERENCES assignments(id),
    sender_participant_id  INTEGER NOT NULL REFERENCES participants(id),
    recipient_participant_id INTEGER NOT NULL REFERENCES participants(id),
    reply_to_id            INTEGER REFERENCES chat_messages(id),
    content                TEXT    NOT NULL,
    created_at             INTEGER NOT NULL,
    delivery_state         TEXT    NOT NULL DEFAULT 'PENDING' CHECK (delivery_state IN ('PENDING','SENT','FAILED','CANCELLED')),
    delivered_at           INTEGER,
    CHECK (sender_participant_id <> recipient_participant_id)
);
CREATE INDEX idx_chat_history ON chat_messages (assignment_id, created_at);
CREATE INDEX idx_chat_rate ON chat_messages (sender_participant_id, created_at);

CREATE TABLE notifications (
    id                  INTEGER PRIMARY KEY,
    game_id             INTEGER,
    telegram_chat_id    INTEGER NOT NULL,
    type                TEXT    NOT NULL,
    template_id         TEXT    NOT NULL,
    payload             TEXT    NOT NULL,
    idempotency_key     TEXT    NOT NULL UNIQUE,
    stream_key          TEXT,
    sequence            INTEGER,
    status              TEXT    NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING','PROCESSING','SENT','FAILED','CANCELLED')),
    attempts            INTEGER NOT NULL DEFAULT 0,
    next_attempt_at     INTEGER,
    lease_until         INTEGER,
    telegram_message_id INTEGER,
    last_error          TEXT,
    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL
);
CREATE INDEX idx_notifications_due ON notifications (status, next_attempt_at);
CREATE INDEX idx_notifications_stream ON notifications (stream_key, sequence);
CREATE INDEX idx_notifications_game ON notifications (game_id, status);

CREATE TABLE scheduled_events (
    id               INTEGER PRIMARY KEY,
    game_id          INTEGER NOT NULL REFERENCES games(id),
    event_type       TEXT    NOT NULL,
    schedule_version INTEGER NOT NULL,
    scheduled_at     INTEGER NOT NULL,
    status           TEXT    NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING','PROCESSING','DONE','CANCELLED')),
    processed_at     INTEGER,
    UNIQUE (game_id, event_type, schedule_version, scheduled_at)
);
CREATE INDEX idx_scheduled_due ON scheduled_events (status, scheduled_at);

CREATE TABLE user_sessions (
    user_id    INTEGER PRIMARY KEY REFERENCES users(id),
    game_id    INTEGER,
    state      TEXT    NOT NULL,
    payload    TEXT    NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX idx_sessions_expiry ON user_sessions (expires_at);

CREATE TABLE processed_updates (
    update_id    INTEGER PRIMARY KEY,
    processed_at INTEGER NOT NULL
);
CREATE INDEX idx_processed_updates_time ON processed_updates (processed_at);

CREATE TABLE audit_log (
    id                INTEGER PRIMARY KEY,
    actor_telegram_id INTEGER,
    game_id           INTEGER,
    action            TEXT    NOT NULL,
    metadata          TEXT    NOT NULL DEFAULT '{}',
    created_at        INTEGER NOT NULL
);
CREATE INDEX idx_audit_game ON audit_log (game_id, created_at);

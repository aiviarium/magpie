-- Magpie on SQLite: the platform's own records (package sqlite/store). Values
-- are JSON in TEXT, ids are 16-byte BLOBs and times are INTEGER Unix
-- microseconds (storage.backend.values_keep_types,
-- storage.backend.times_to_the_microsecond).

CREATE TABLE audit (
    seq      INTEGER PRIMARY KEY AUTOINCREMENT,
    at       INTEGER NOT NULL,
    actor    TEXT NOT NULL,
    via      TEXT,
    action   TEXT NOT NULL,
    subject  TEXT,
    details  TEXT NOT NULL DEFAULT '{}',
    outcome  TEXT
);
CREATE INDEX magpie_audit_action ON audit (action, seq DESC);

CREATE TABLE blobs (
    id           BLOB PRIMARY KEY,
    sha256       BLOB NOT NULL,
    size         INTEGER NOT NULL,
    content_type TEXT NOT NULL,
    name         TEXT NOT NULL,
    created_by   TEXT NOT NULL,
    created_at   INTEGER NOT NULL
);
CREATE INDEX magpie_blobs_sha256 ON blobs (sha256);

CREATE TABLE groups (
    id          BLOB PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE,
    description TEXT NOT NULL DEFAULT '',
    builtin     INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL
);

CREATE TABLE users (
    id           BLOB PRIMARY KEY,
    principal    TEXT NOT NULL UNIQUE CHECK (principal LIKE 'user:_%'),
    name         TEXT NOT NULL,
    email        TEXT,
    disabled     INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL,
    last_seen_at INTEGER,
    login        TEXT,
    handle       TEXT,
    pronouns     TEXT NOT NULL DEFAULT '',
    avatar       BLOB REFERENCES blobs (id) ON DELETE SET NULL
);

CREATE TABLE group_members (
    group_id BLOB NOT NULL REFERENCES groups (id) ON DELETE CASCADE,
    user_id  BLOB NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    PRIMARY KEY (group_id, user_id)
);

CREATE TABLE grants (
    resource   TEXT NOT NULL,
    principal  TEXT NOT NULL,
    level      INTEGER NOT NULL CHECK (level BETWEEN 1 AND 3),
    created_by TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    PRIMARY KEY (resource, principal)
);

CREATE TABLE owners (
    resource  TEXT PRIMARY KEY,
    principal TEXT NOT NULL
);

CREATE TABLE parents (
    resource TEXT PRIMARY KEY,
    parent   TEXT NOT NULL
);

CREATE TABLE storage (
    namespace  TEXT NOT NULL,
    scope      TEXT NOT NULL CHECK (scope IN ('global', 'space', 'user')),
    owner      TEXT NOT NULL,
    key        TEXT NOT NULL,
    value      TEXT NOT NULL,
    revision   INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (namespace, scope, owner, key)
);

CREATE TABLE secrets (
    namespace  TEXT NOT NULL,
    owner      TEXT NOT NULL,
    name       TEXT NOT NULL,
    sealed     BLOB NOT NULL,
    updated_by TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (namespace, owner, name),
    CHECK (name <> '' AND namespace <> '')
);

CREATE TABLE leases (
    name       TEXT PRIMARY KEY,
    holder     TEXT,
    fence      INTEGER NOT NULL,
    expires_at INTEGER
);

CREATE TABLE jobs (
    id                BLOB PRIMARY KEY,
    kind              TEXT NOT NULL,
    subject           TEXT,
    params            TEXT NOT NULL DEFAULT '{}',
    state             TEXT NOT NULL,
    attempt           INTEGER NOT NULL DEFAULT 0,
    max_attempts      INTEGER NOT NULL,
    run_after         INTEGER NOT NULL,
    fence             INTEGER NOT NULL DEFAULT 0,
    claimed_by        TEXT,
    claimed_until     INTEGER,
    cancel_requested  INTEGER NOT NULL DEFAULT 0,
    progress          TEXT,
    result            TEXT,
    failure           TEXT,
    log_size          INTEGER NOT NULL DEFAULT 0,
    idempotency_key   TEXT,
    created_by        TEXT NOT NULL,
    parent            BLOB,
    created_at        INTEGER NOT NULL,
    started_at        INTEGER,
    finished_at       INTEGER
);
CREATE UNIQUE INDEX magpie_jobs_idempotent ON jobs (kind, idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE INDEX magpie_jobs_ready ON jobs (state, run_after);
CREATE INDEX magpie_jobs_claimed ON jobs (state, claimed_until);

CREATE TABLE job_log (
    job_id  BLOB NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    seq     INTEGER NOT NULL,
    at      INTEGER NOT NULL,
    attempt INTEGER NOT NULL,
    level   TEXT NOT NULL CHECK (level IN ('debug', 'info', 'warn', 'error')),
    text    TEXT NOT NULL,
    fields  TEXT,
    PRIMARY KEY (job_id, seq)
);

CREATE TABLE topic_messages (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    topic        TEXT NOT NULL,
    payload      TEXT NOT NULL,
    published_by TEXT NOT NULL,
    published_at INTEGER NOT NULL
);
CREATE INDEX magpie_topic_messages_topic ON topic_messages (topic, seq);

CREATE TABLE topic_subscriptions (
    topic        TEXT NOT NULL,
    subscription TEXT NOT NULL,
    acked        INTEGER NOT NULL,
    attempts     INTEGER NOT NULL DEFAULT 0,
    not_before   INTEGER,
    PRIMARY KEY (topic, subscription)
);

CREATE TABLE dead_letters (
    topic        TEXT NOT NULL,
    subscription TEXT NOT NULL,
    seq          INTEGER NOT NULL,
    attempts     INTEGER NOT NULL,
    failure      TEXT NOT NULL,
    retry        INTEGER NOT NULL DEFAULT 0,
    at           INTEGER NOT NULL,
    PRIMARY KEY (topic, subscription, seq)
);

CREATE TABLE notifications (
    id          BLOB PRIMARY KEY,
    recipient   TEXT NOT NULL REFERENCES users (principal) ON DELETE CASCADE,
    kind        TEXT NOT NULL,
    title       TEXT NOT NULL,
    body        TEXT NOT NULL DEFAULT '',
    link        TEXT NOT NULL DEFAULT '',
    data        TEXT NOT NULL DEFAULT '{}',
    actions     TEXT NOT NULL DEFAULT '[]',
    sender      TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    read_at     INTEGER,
    answer      TEXT,
    answered_at INTEGER
);
CREATE INDEX magpie_notifications_recipient ON notifications (recipient, id DESC);

CREATE TABLE notification_prefs (
    recipient TEXT NOT NULL REFERENCES users (principal) ON DELETE CASCADE,
    kind      TEXT NOT NULL,
    muted     INTEGER NOT NULL,
    native    INTEGER NOT NULL,
    PRIMARY KEY (recipient, kind)
);

INSERT INTO groups (id, name, description, builtin, created_at)
VALUES (randomblob(16), 'admins', 'People who manage the installation.', 1, unixepoch('subsec') * 1000000);

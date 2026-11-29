-- The facilities: jobs and their log, leases, durable topics, people and
-- groups, notifications, stored values, grants on resources and the audit
-- record. Values are jsonb in the encoding of platform/internal/dyn.

CREATE TABLE rookery.jobs (
    id               uuid PRIMARY KEY,
    kind             text NOT NULL,
    subject          text,
    params           jsonb NOT NULL DEFAULT '{}',
    state            text NOT NULL CHECK (state IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    attempt          integer NOT NULL DEFAULT 0,
    max_attempts     integer NOT NULL CHECK (max_attempts BETWEEN 1 AND 100),
    run_after        timestamptz NOT NULL DEFAULT now(),
    -- Goes up with each claim; a worker's every write names it.
    fence            bigint NOT NULL DEFAULT 0,
    claimed_by       text,
    claimed_until    timestamptz,
    cancel_requested boolean NOT NULL DEFAULT false,
    progress         jsonb,
    result           jsonb,
    failure          jsonb,
    log_size         bigint NOT NULL DEFAULT 0,
    idempotency_key  text,
    created_by       text NOT NULL,
    parent           uuid,
    created_at       timestamptz NOT NULL DEFAULT now(),
    started_at       timestamptz,
    finished_at      timestamptz
);

CREATE UNIQUE INDEX jobs_idempotency ON rookery.jobs (kind, idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE INDEX jobs_ready ON rookery.jobs (run_after, id) WHERE state = 'queued';
CREATE INDEX jobs_running ON rookery.jobs (claimed_until) WHERE state = 'running';
CREATE INDEX jobs_subject ON rookery.jobs (subject, id DESC) WHERE subject IS NOT NULL;
CREATE INDEX jobs_parent ON rookery.jobs (parent) WHERE parent IS NOT NULL;

CREATE TABLE rookery.job_log (
    job_id  uuid NOT NULL REFERENCES rookery.jobs (id) ON DELETE CASCADE,
    seq     bigint NOT NULL,
    at      timestamptz NOT NULL DEFAULT now(),
    attempt integer NOT NULL,
    level   text NOT NULL CHECK (level IN ('debug', 'info', 'warn', 'error')),
    text    text NOT NULL,
    fields  jsonb,
    PRIMARY KEY (job_id, seq)
);

-- The fence goes up each time a lease changes hands, and stays when it is
-- released.
CREATE TABLE rookery.leases (
    name       text PRIMARY KEY,
    holder     text,
    fence      bigint NOT NULL,
    expires_at timestamptz
);

CREATE TABLE rookery.topic_messages (
    seq          bigserial PRIMARY KEY,
    topic        text NOT NULL,
    payload      jsonb NOT NULL,
    published_by text NOT NULL,
    published_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX topic_messages_topic ON rookery.topic_messages (topic, seq);

CREATE TABLE rookery.topic_subscriptions (
    topic        text NOT NULL,
    subscription text NOT NULL,
    -- Every message up to here is acknowledged or dead.
    acked        bigint NOT NULL,
    -- Deliveries of the message after acked, and when it may come again.
    attempts     integer NOT NULL DEFAULT 0,
    not_before   timestamptz,
    PRIMARY KEY (topic, subscription)
);

CREATE TABLE rookery.dead_letters (
    topic        text NOT NULL,
    subscription text NOT NULL,
    seq          bigint NOT NULL REFERENCES rookery.topic_messages (seq) ON DELETE CASCADE,
    attempts     integer NOT NULL,
    failure      jsonb NOT NULL,
    -- Delivered to its subscription again, before the messages after its
    -- cursor.
    retry        boolean NOT NULL DEFAULT false,
    at           timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (topic, subscription, seq)
);

-- People, by the principal the hub names them with.
CREATE TABLE rookery.users (
    id           uuid PRIMARY KEY,
    principal    text NOT NULL UNIQUE CHECK (principal LIKE 'user:_%'),
    name         text NOT NULL,
    email        text,
    disabled     boolean NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz
);

CREATE INDEX users_email ON rookery.users (lower(email));

CREATE TABLE rookery.groups (
    id          uuid PRIMARY KEY,
    name        text NOT NULL UNIQUE,
    description text NOT NULL DEFAULT '',
    builtin     boolean NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT now()
);

INSERT INTO rookery.groups (id, name, description, builtin)
VALUES (gen_random_uuid(), 'admins', 'People who manage the installation.', true);

CREATE TABLE rookery.group_members (
    group_id uuid NOT NULL REFERENCES rookery.groups (id) ON DELETE CASCADE,
    user_id  uuid NOT NULL REFERENCES rookery.users (id) ON DELETE CASCADE,
    PRIMARY KEY (group_id, user_id)
);

CREATE INDEX group_members_user ON rookery.group_members (user_id);

CREATE TABLE rookery.notifications (
    id          uuid PRIMARY KEY,
    recipient   text NOT NULL REFERENCES rookery.users (principal) ON DELETE CASCADE,
    kind        text NOT NULL,
    title       text NOT NULL,
    body        text NOT NULL DEFAULT '',
    link        text NOT NULL DEFAULT '',
    data        jsonb NOT NULL DEFAULT '{}',
    actions     jsonb NOT NULL DEFAULT '[]',
    sender      text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    read_at     timestamptz,
    answer      text,
    answered_at timestamptz
);

CREATE INDEX notifications_recipient ON rookery.notifications (recipient, id DESC);

CREATE TABLE rookery.notification_prefs (
    recipient text NOT NULL REFERENCES rookery.users (principal) ON DELETE CASCADE,
    kind      text NOT NULL,
    muted     boolean NOT NULL,
    native    boolean NOT NULL,
    PRIMARY KEY (recipient, kind)
);

-- Stored values: owner is '' for global, a space's id for space, and a
-- person's principal for user.
CREATE TABLE rookery.storage (
    namespace  text NOT NULL,
    scope      text NOT NULL CHECK (scope IN ('global', 'space', 'user')),
    owner      text NOT NULL,
    key        text NOT NULL,
    value      jsonb NOT NULL,
    revision   bigint NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (namespace, scope, owner, key)
);

-- Grants on any resource URI. Levels: 1 view, 2 use, 3 manage.
CREATE TABLE rookery.grants (
    resource   text NOT NULL,
    principal  text NOT NULL,
    level      smallint NOT NULL CHECK (level BETWEEN 1 AND 3),
    created_by text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (resource, principal)
);

CREATE INDEX grants_principal ON rookery.grants (principal);

CREATE TABLE rookery.owners (
    resource  text PRIMARY KEY,
    principal text NOT NULL
);

-- A resource inherits the grants of the one it is in.
CREATE TABLE rookery.parents (
    resource text PRIMARY KEY,
    parent   text NOT NULL
);

CREATE TABLE rookery.audit (
    seq     bigserial PRIMARY KEY,
    at      timestamptz NOT NULL DEFAULT now(),
    actor   text NOT NULL,
    via     text,
    action  text NOT NULL,
    subject text,
    details jsonb NOT NULL DEFAULT '{}',
    outcome jsonb
);

CREATE INDEX audit_action ON rookery.audit (action, seq DESC);
CREATE INDEX audit_subject ON rookery.audit (subject, seq DESC) WHERE subject IS NOT NULL;

-- Signals wake whoever waits in any process on this database: a job that
-- changed or may be ready, a topic, a person's inbox, the audit record.
-- Postgres folds repeats within a transaction.
CREATE FUNCTION rookery.signal_job() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('rookery_signals', 'job:' || replace(NEW.id::text, '-', ''));
    IF NEW.state = 'queued' THEN
        PERFORM pg_notify('rookery_signals', 'jobs');
    END IF;
    RETURN NULL;
END $$;

CREATE TRIGGER jobs_signal AFTER INSERT OR UPDATE ON rookery.jobs
    FOR EACH ROW EXECUTE FUNCTION rookery.signal_job();

CREATE FUNCTION rookery.signal_topic() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM pg_notify('rookery_signals', 'topic:' || OLD.topic);
    ELSE
        PERFORM pg_notify('rookery_signals', 'topic:' || NEW.topic);
    END IF;
    RETURN NULL;
END $$;

CREATE TRIGGER topic_messages_signal AFTER INSERT ON rookery.topic_messages
    FOR EACH ROW EXECUTE FUNCTION rookery.signal_topic();
CREATE TRIGGER topic_subscriptions_signal AFTER UPDATE ON rookery.topic_subscriptions
    FOR EACH ROW EXECUTE FUNCTION rookery.signal_topic();
CREATE TRIGGER dead_letters_signal AFTER INSERT OR UPDATE OR DELETE ON rookery.dead_letters
    FOR EACH ROW EXECUTE FUNCTION rookery.signal_topic();

CREATE FUNCTION rookery.signal_inbox() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('rookery_signals', 'notify:' || NEW.recipient);
    RETURN NULL;
END $$;

CREATE TRIGGER notifications_signal AFTER INSERT ON rookery.notifications
    FOR EACH ROW EXECUTE FUNCTION rookery.signal_inbox();

CREATE FUNCTION rookery.signal_audit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('rookery_signals', 'audit');
    RETURN NULL;
END $$;

CREATE TRIGGER audit_signal AFTER INSERT ON rookery.audit
    FOR EACH STATEMENT EXECUTE FUNCTION rookery.signal_audit();

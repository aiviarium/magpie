-- The data layer: spaces, the collections plugins declare and
-- their migrations, the change feed, history, sequences and idempotency
-- keys. A plugin's collections are tables in the schema p_<plugin>.

CREATE TABLE magpie.spaces (
    id         uuid PRIMARY KEY,
    slug       text NOT NULL UNIQUE CHECK (slug <> ''),
    name       text NOT NULL,
    kind       text NOT NULL,
    owner      text NOT NULL,
    personal   boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- One personal space per person.
CREATE UNIQUE INDEX spaces_personal ON magpie.spaces (owner) WHERE personal;

-- The kinds of space plugins contribute (contributes.spaceKinds).
CREATE TABLE magpie.space_kinds (
    plugin      text NOT NULL,
    kind        text NOT NULL,
    label       text NOT NULL,
    description text,
    PRIMARY KEY (plugin, kind)
);

-- The collections each plugin declared, as it declared them, and the
-- manifest migrations that ran.
CREATE TABLE magpie.plugin_schemas (
    plugin      text PRIMARY KEY,
    version     bigint NOT NULL DEFAULT 0,
    collections jsonb NOT NULL DEFAULT '[]',
    -- false once the plugin is uninstalled with its data kept
    installed   boolean NOT NULL DEFAULT true,
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE magpie.plugin_migrations (
    plugin     text NOT NULL,
    version    bigint NOT NULL,
    applied_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (plugin, version)
);

-- The change feed: every write of a row, in commit order. seq comes from
-- change_counter, whose row lock orders the writers' commits.
CREATE TABLE magpie.changes (
    seq        bigint PRIMARY KEY,
    plugin     text NOT NULL,
    collection text NOT NULL,
    id         uuid NOT NULL,
    op         text NOT NULL CHECK (op IN ('insert', 'update', 'delete', 'restore', 'purge')),
    rev        bigint NOT NULL,
    space_id   uuid,
    user_id    uuid,
    by         text NOT NULL,
    at         timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX changes_collection ON magpie.changes (plugin, collection, seq);
CREATE INDEX changes_at ON magpie.changes (at);

CREATE TABLE magpie.change_counter (
    singleton       boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    seq             bigint NOT NULL DEFAULT 0,
    trimmed_through bigint NOT NULL DEFAULT 0
);

INSERT INTO magpie.change_counter DEFAULT VALUES;

CREATE FUNCTION magpie.signal_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('magpie_signals', 'data:' || NEW.plugin || '/' || NEW.collection);
    RETURN NULL;
END $$;

CREATE TRIGGER changes_signal AFTER INSERT ON magpie.changes
    FOR EACH ROW EXECUTE FUNCTION magpie.signal_change();

-- Field by field history of collections with history on:
-- {"field": {"b": before, "a": after}}, either absent when not set.
CREATE TABLE magpie.history (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    plugin     text NOT NULL,
    collection text NOT NULL,
    row_id     uuid NOT NULL,
    rev        bigint NOT NULL,
    op         text NOT NULL,
    changes    jsonb NOT NULL,
    principal  text NOT NULL,
    at         timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX history_row ON magpie.history (plugin, collection, row_id, id DESC);

-- Counters of sequence fields, per space, person or installation.
CREATE TABLE magpie.sequences (
    plugin     text NOT NULL,
    collection text NOT NULL,
    field      text NOT NULL,
    scope_key  text NOT NULL DEFAULT '',
    value      bigint NOT NULL,
    PRIMARY KEY (plugin, collection, field, scope_key)
);

-- Writes that carried an idempotency key: a hash of the request and what
-- it answered, recorded in the write's transaction.
CREATE TABLE magpie.idempotency (
    scope        text NOT NULL,
    key          text NOT NULL,
    request_hash text NOT NULL,
    response     jsonb NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    PRIMARY KEY (scope, key)
);

CREATE INDEX idempotency_expires ON magpie.idempotency (expires_at);

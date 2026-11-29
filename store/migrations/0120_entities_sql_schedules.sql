-- Entities and their references, raw SQL of plugins, schedules and
-- webhooks (phase 5b). Access to an entity is Access's: a registered
-- entity's owner and parent (its parent entity, or its space) are set
-- there, so grants are inherited along them.

-- Everything with a URI that plugins and Rookery register, so others can
-- find, reference and search it.
CREATE TABLE rookery.entities (
    scheme      text NOT NULL,
    id          text NOT NULL,
    uri         text GENERATED ALWAYS AS (scheme || '://' || id) STORED,
    -- The namespace that registered it: a plugin, or rookery.
    namespace   text NOT NULL,
    title       text NOT NULL DEFAULT '',
    subtitle    text,
    icon        text,
    space_id    uuid,
    parent      text,
    private     boolean NOT NULL DEFAULT false,
    owner       text,
    search_text text NOT NULL DEFAULT '',
    search      tsvector NOT NULL DEFAULT ''::tsvector,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (scheme, id)
);

CREATE UNIQUE INDEX entities_uri ON rookery.entities (uri);
CREATE INDEX entities_parent ON rookery.entities (parent);
CREATE INDEX entities_space ON rookery.entities (space_id);
CREATE INDEX entities_search ON rookery.entities USING gin (search);
CREATE INDEX entities_updated ON rookery.entities (updated_at DESC);

-- A URI that names another entity: resolving it gives the target.
CREATE TABLE rookery.entity_aliases (
    uri        text PRIMARY KEY,
    target     text NOT NULL,
    namespace  text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX entity_aliases_target ON rookery.entity_aliases (target);

-- References between entities. A reference to an entity that is not
-- there is dangling; it stays, so it heals when the entity comes back.
CREATE TABLE rookery.refs (
    src        text NOT NULL,
    field      text NOT NULL DEFAULT '',
    dst        text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (src, field, dst)
);

CREATE INDEX refs_dst ON rookery.refs (dst);

-- Raw SQL of plugins: one row per plugin that has it, with its role,
-- whether its services may connect directly, and the role's password,
-- sealed.
CREATE TABLE rookery.plugin_sql (
    plugin           text PRIMARY KEY,
    role_name        text NOT NULL,
    direct           boolean NOT NULL DEFAULT false,
    password_sealed  bytea NOT NULL,
    password_version integer NOT NULL DEFAULT 1,
    updated_at       timestamptz NOT NULL DEFAULT now()
);

-- The SQL migrations (migrations/sql/<version>_<name>.sql) a plugin's raw
-- schema has had.
CREATE TABLE rookery.plugin_sql_migrations (
    plugin     text NOT NULL,
    version    bigint NOT NULL,
    name       text NOT NULL,
    checksum   text NOT NULL,
    applied_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (plugin, version)
);

-- Schedules that enqueue jobs, by cron expression in a time zone or by
-- interval. A schedule is its namespace's: a plugin's, or a person's
-- (user.<sub>), or rookery.
CREATE TABLE rookery.schedules (
    id            uuid PRIMARY KEY,
    namespace     text NOT NULL,
    name          text NOT NULL CHECK (name <> ''),
    kind          text NOT NULL,
    params        jsonb NOT NULL DEFAULT '{}',
    subject       text,
    max_attempts  integer,
    cron          text,
    interval_secs bigint,
    timezone      text NOT NULL DEFAULT 'UTC',
    missed        text NOT NULL DEFAULT 'skip' CHECK (missed IN ('once', 'skip', 'all')),
    enabled       boolean NOT NULL DEFAULT true,
    -- Declared in its plugin's manifest, rather than made with create.
    declared      boolean NOT NULL DEFAULT false,
    created_by    text NOT NULL,
    next_run_at   timestamptz,
    last_run_at   timestamptz,
    last_job_id   uuid,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    CHECK ((cron IS NULL) <> (interval_secs IS NULL)),
    UNIQUE (namespace, name)
);

CREATE INDEX schedules_due ON rookery.schedules (next_run_at) WHERE enabled;

-- Webhooks plugins declare, served at /hooks/<plugin>/<name>.
CREATE TABLE rookery.webhooks (
    plugin     text NOT NULL,
    name       text NOT NULL,
    -- The kind of job a delivery starts, <plugin>.<job>.
    job        text NOT NULL,
    -- How deliveries are verified, as the manifest says (scheme and its
    -- options), and the largest body taken.
    verify     jsonb NOT NULL,
    max_bytes  integer NOT NULL,
    -- The secret deliveries are checked with, sealed; null until set.
    secret     bytea,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (plugin, name)
);

-- The last deliveries of each webhook, accepted or refused. Only the
-- newest few per webhook are kept.
CREATE TABLE rookery.webhook_deliveries (
    id          uuid PRIMARY KEY,
    plugin      text NOT NULL,
    name        text NOT NULL,
    status      integer NOT NULL,
    outcome     text NOT NULL CHECK (outcome IN ('accepted', 'duplicate', 'refused')),
    reason      text,
    replay_key  text,
    bytes       integer NOT NULL DEFAULT 0,
    received_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX webhook_deliveries_hook ON rookery.webhook_deliveries (plugin, name, received_at DESC);
CREATE UNIQUE INDEX webhook_deliveries_replay ON rookery.webhook_deliveries (plugin, name, replay_key)
    WHERE replay_key IS NOT NULL AND outcome = 'accepted';

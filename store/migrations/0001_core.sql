-- The store core: hosts, sealed secrets, settings, and what the hub's
-- document is computed from (hub links and grants).

CREATE TABLE rookery.hosts (
    id               uuid PRIMARY KEY,
    name             text NOT NULL UNIQUE CHECK (name <> ''),
    type             text NOT NULL CHECK (type IN ('managed', 'nest', 'workstation')),
    labels           jsonb NOT NULL DEFAULT '{}',
    profile_revision bigint NOT NULL DEFAULT 0,
    created_at       timestamptz NOT NULL DEFAULT now(),
    last_seen_at     timestamptz
);

CREATE TABLE rookery.secrets (
    scope      text NOT NULL,
    name       text NOT NULL,
    sealed     bytea NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, name)
);

CREATE TABLE rookery.settings (
    key        text PRIMARY KEY,
    value      jsonb NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE rookery.hub_links (
    node        text PRIMARY KEY,
    secret_name text NOT NULL UNIQUE,
    credential  bytea NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE rookery.hub_grants (
    principal text NOT NULL,
    facet     text NOT NULL,
    level     text NOT NULL CHECK (level IN ('view', 'use', 'manage')),
    PRIMARY KEY (principal, facet)
);

-- Every change to what the hub's document is computed from wakes the
-- leader's reconciler, in this process or another.
CREATE FUNCTION rookery.notify_changes() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('rookery_changes', TG_TABLE_NAME);
    RETURN NULL;
END $$;

CREATE TRIGGER hosts_changed AFTER INSERT OR UPDATE OR DELETE ON rookery.hosts
    FOR EACH STATEMENT EXECUTE FUNCTION rookery.notify_changes();
CREATE TRIGGER hub_links_changed AFTER INSERT OR UPDATE OR DELETE ON rookery.hub_links
    FOR EACH STATEMENT EXECUTE FUNCTION rookery.notify_changes();
CREATE TRIGGER hub_grants_changed AFTER INSERT OR UPDATE OR DELETE ON rookery.hub_grants
    FOR EACH STATEMENT EXECUTE FUNCTION rookery.notify_changes();

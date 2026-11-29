-- Declared settings, namespaced secrets, connections and blobs (phase 5b).
-- rookery.settings and rookery.secrets of 0001 stay: they are the
-- installation's own key/value settings and the domain's sealed values.

-- What plugins' manifests declare, so every server reads the same.
CREATE TABLE rookery.setting_decls (
    namespace   text NOT NULL,
    key         text NOT NULL,
    decl        jsonb NOT NULL,
    PRIMARY KEY (namespace, key)
);

-- A value at one scope: default (the namespace's changed default), global,
-- space (space_id) or user (principal). Secret-typed values are sealed.
CREATE TABLE rookery.setting_values (
    namespace   text NOT NULL,
    key         text NOT NULL,
    scope       text NOT NULL CHECK (scope IN ('default', 'global', 'space', 'user')),
    space_id    uuid,
    principal   text,
    value       jsonb,
    sealed      bytea,
    updated_by  text NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    CHECK ((scope = 'space') = (space_id IS NOT NULL)),
    CHECK ((scope = 'user') = (principal IS NOT NULL)),
    CHECK ((value IS NULL) <> (sealed IS NULL))
);
CREATE UNIQUE INDEX setting_values_key ON rookery.setting_values
    (namespace, key, scope, coalesce(space_id, '00000000-0000-0000-0000-000000000000'), coalesce(principal, ''));

-- A namespace's secrets: owner '' for the namespace's global ones, a
-- principal for a person's own.
CREATE TABLE rookery.ns_secrets (
    namespace   text NOT NULL,
    owner       text NOT NULL,
    name        text NOT NULL CHECK (name <> ''),
    sealed      bytea NOT NULL,
    updated_by  text NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (namespace, owner, name)
);

-- Connection types plugins declare, by id (<plugin>.<type>).
CREATE TABLE rookery.connection_types (
    id          text PRIMARY KEY,
    plugin      text NOT NULL,
    decl        jsonb NOT NULL
);
CREATE INDEX connection_types_plugin ON rookery.connection_types (plugin);

-- Connections: a plain config and named secrets sealed together.
CREATE TABLE rookery.connections (
    id          uuid PRIMARY KEY,
    type        text NOT NULL,
    name        text NOT NULL CHECK (name <> ''),
    scope       text NOT NULL CHECK (scope IN ('global', 'space', 'user')),
    space_id    uuid,
    owner       text,
    config      jsonb NOT NULL DEFAULT '{}',
    secret_names text[] NOT NULL DEFAULT '{}',
    sealed      bytea,
    created_by  text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    CHECK ((scope = 'space') = (space_id IS NOT NULL)),
    CHECK ((scope = 'user') = (owner IS NOT NULL))
);
CREATE UNIQUE INDEX connections_name ON rookery.connections
    (type, scope, coalesce(space_id, '00000000-0000-0000-0000-000000000000'), coalesce(owner, ''), lower(name));

-- Blobs: the bytes are files named by their SHA-256 in the blob
-- directory; a row says what each is and whose.
CREATE TABLE rookery.blobs (
    id           uuid PRIMARY KEY,
    sha256       bytea NOT NULL,
    size         bigint NOT NULL CHECK (size >= 0),
    content_type text NOT NULL,
    name         text NOT NULL,
    created_by   text NOT NULL,
    plugin       text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX blobs_sha256 ON rookery.blobs (sha256);

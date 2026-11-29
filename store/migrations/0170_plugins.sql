-- Installed plugins and the keys their client halves are signed with
-- (phase 5b, platform/plugins).

-- A plugin installed from a folder: the folder, plugin.json as read at
-- install, and whether it runs.
CREATE TABLE rookery.plugins (
    id            text PRIMARY KEY,
    dir           text NOT NULL,
    source        text NOT NULL DEFAULT '',
    source_commit text NOT NULL DEFAULT '',
    manifest      jsonb NOT NULL,
    enabled       boolean NOT NULL DEFAULT true,
    problem       text NOT NULL DEFAULT '',
    installed_at  timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

-- Ed25519 keys of the Web Profile, sealed: "root", made at the first
-- start, and "plugin:<id>", each plugin's publisher key, which the root
-- certifies for the namespace rookery.p.<id>.
CREATE TABLE rookery.web_keys (
    name        text PRIMARY KEY,
    sealed      bytea NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

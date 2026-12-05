-- One record per installed plugin: its manifest and the definition it was
-- evaluated to and accepted with, its version, and the source and commit
-- it came from. Nothing is carried over from the table this replaces.
DROP TABLE rookery.plugins;

CREATE TABLE rookery.plugins (
    id            text PRIMARY KEY,
    source        text NOT NULL DEFAULT '',
    source_commit text NOT NULL DEFAULT '',
    version       text NOT NULL,
    manifest      bytea NOT NULL,
    definition    bytea NOT NULL,
    dir           text NOT NULL DEFAULT '',
    enabled       boolean NOT NULL DEFAULT true,
    problem       text NOT NULL DEFAULT '',
    installed_at  timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

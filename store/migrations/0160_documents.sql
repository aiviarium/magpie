-- Documents people edit together. A document is a Yjs
-- document: a compacted snapshot and the updates since, one row each, in
-- order. The extension host keeps the live replica and writes here through
-- magpie.doctable; Go keeps the rows, versions and permissions. A
-- document's resource is document://<32 hex>, whose parent in the grants
-- is the entity it is attached to.

CREATE TABLE magpie.documents (
    id           uuid PRIMARY KEY,
    plugin       text,
    parent       text NOT NULL CHECK (parent <> ''),
    space_id     uuid,
    title        text NOT NULL DEFAULT '',
    -- What the content puts in the indexes: the first line of the first
    -- block, the plain text and the entities it mentions.
    content_title text NOT NULL DEFAULT '',
    search_text  text NOT NULL DEFAULT '',
    mentions     text[] NOT NULL DEFAULT '{}',
    created_at   timestamptz NOT NULL DEFAULT now(),
    created_by   text NOT NULL,
    updated_at   timestamptz NOT NULL DEFAULT now(),
    updated_by   text,
    snapshot     bytea,
    snapshot_seq bigint NOT NULL DEFAULT 0,
    indexed_at   timestamptz
);

CREATE INDEX documents_by_parent ON magpie.documents (parent, created_at);

CREATE TABLE magpie.document_updates (
    document_id uuid NOT NULL REFERENCES magpie.documents (id) ON DELETE CASCADE,
    seq         bigint NOT NULL,
    data        bytea NOT NULL,
    actor       text,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (document_id, seq)
);

CREATE TABLE magpie.document_versions (
    id          uuid PRIMARY KEY,
    document_id uuid NOT NULL REFERENCES magpie.documents (id) ON DELETE CASCADE,
    kind        text NOT NULL CHECK (kind IN ('auto', 'named', 'restore')),
    name        text,
    data        bytea NOT NULL,
    created_by  text,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX document_versions_by_document ON magpie.document_versions (document_id, created_at DESC);

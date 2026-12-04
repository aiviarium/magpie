-- What spaces such as projects work from: repositories, folders on hosts
-- and documents (any entity), in an order people set. A source goes with
-- its space, its repository or its host; a document that goes stays
-- listed for who may view the space, and isn't visible. A label is what a
-- member named the source for the space, or null: a source's own name is
-- read when it is shown, for who may see it.

CREATE TABLE rookery.space_sources (
    id            uuid PRIMARY KEY,
    space_id      uuid NOT NULL REFERENCES rookery.spaces (id) ON DELETE CASCADE,
    kind          text NOT NULL CHECK (kind IN ('repository', 'folder', 'document')),
    label         text CHECK (label <> ''),
    repository_id uuid REFERENCES rookery.repositories (id) ON DELETE CASCADE,
    host_id       uuid REFERENCES rookery.hosts (id) ON DELETE CASCADE,
    path          text,
    uri           text,
    position      integer NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    created_by    text NOT NULL,
    CHECK ((kind = 'repository') = (repository_id IS NOT NULL)),
    CHECK ((kind = 'folder') = (host_id IS NOT NULL AND path IS NOT NULL)),
    CHECK ((kind = 'document') = (uri IS NOT NULL))
);

CREATE INDEX space_sources_order ON rookery.space_sources (space_id, position);
CREATE UNIQUE INDEX space_sources_repository ON rookery.space_sources (space_id, repository_id) WHERE repository_id IS NOT NULL;
CREATE UNIQUE INDEX space_sources_folder ON rookery.space_sources (space_id, host_id, path) WHERE host_id IS NOT NULL;
CREATE UNIQUE INDEX space_sources_document ON rookery.space_sources (space_id, uri) WHERE uri IS NOT NULL;

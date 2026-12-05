-- Sources: repositories registered as a provider's facet and locator, and
-- the general parts plugins build on: change requests, statuses, actions
-- and their runs, and a timeline of events. Access is Access's: a
-- repository's resource repository://<id> sits in its space, if any.

CREATE TABLE rookery.repositories (
    id           uuid PRIMARY KEY,
    name         text NOT NULL,
    space_id     uuid,
    provider     text NOT NULL,
    locator      text NOT NULL,
    description  text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    created_by   text NOT NULL,
    last_change  bigint NOT NULL DEFAULT 0,
    UNIQUE (provider, locator)
);

CREATE INDEX repositories_space ON rookery.repositories (space_id);

CREATE TABLE rookery.change_requests (
    id               uuid PRIMARY KEY,
    repository       uuid NOT NULL REFERENCES rookery.repositories (id) ON DELETE CASCADE,
    number           bigint NOT NULL,
    title            text NOT NULL,
    description      text NOT NULL DEFAULT '',
    author           text NOT NULL,
    source           text NOT NULL,
    target           text NOT NULL,
    source_revision  text,
    state            text NOT NULL,
    category         text NOT NULL CHECK (category IN ('open', 'merged', 'closed')),
    draft            boolean NOT NULL DEFAULT false,
    external_system  text,
    external_id      text,
    external_url     text,
    merged_revision  text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    closed_at        timestamptz,
    UNIQUE (repository, number),
    UNIQUE (repository, external_system, external_id)
);

CREATE INDEX change_requests_by_update ON rookery.change_requests (repository, updated_at DESC, id);

CREATE TABLE rookery.change_reviewers (
    change     uuid NOT NULL REFERENCES rookery.change_requests (id) ON DELETE CASCADE,
    principal  text NOT NULL,
    -- Whether they were asked, as against reviewing unasked.
    requested  boolean NOT NULL DEFAULT false,
    verdict    text CHECK (verdict IN ('approved', 'changesRequested', 'commented')),
    at         timestamptz,
    PRIMARY KEY (change, principal)
);

CREATE INDEX change_reviewers_principal ON rookery.change_reviewers (principal);

CREATE TABLE rookery.change_comments (
    id          uuid PRIMARY KEY,
    change      uuid NOT NULL REFERENCES rookery.change_requests (id) ON DELETE CASCADE,
    author      text NOT NULL,
    body        text NOT NULL,
    path        text,
    line        bigint,
    revision    text,
    verdict     text,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX change_comments_change ON rookery.change_comments (change, created_at);

-- A target is a repository, a revision or branch of it (ref), or a change
-- request; target_key is one text for each: kind:ref or change:<id>.
CREATE TABLE rookery.source_statuses (
    repository   uuid NOT NULL REFERENCES rookery.repositories (id) ON DELETE CASCADE,
    target_key   text NOT NULL,
    kind         text NOT NULL,
    ref          text,
    change       uuid REFERENCES rookery.change_requests (id) ON DELETE CASCADE,
    namespace    text NOT NULL,
    name         text NOT NULL,
    state        text NOT NULL,
    summary      text NOT NULL,
    details_url  text,
    log          text,
    data         jsonb,
    by           text NOT NULL,
    at           timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (repository, target_key, namespace, name)
);

CREATE TABLE rookery.source_actions (
    namespace     text NOT NULL,
    id            text NOT NULL,
    label         text NOT NULL,
    help          text,
    applies_to    text[] NOT NULL,
    repositories  uuid[] NOT NULL DEFAULT '{}',
    categories    text[] NOT NULL DEFAULT '{}',
    abilities     text[] NOT NULL DEFAULT '{}',
    form          jsonb NOT NULL DEFAULT '[]',
    confirm       text,
    grp           text,
    updated_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (namespace, id)
);

CREATE TABLE rookery.source_invocations (
    id           uuid PRIMARY KEY,
    namespace    text NOT NULL,
    action       text NOT NULL,
    repository   uuid NOT NULL REFERENCES rookery.repositories (id) ON DELETE CASCADE,
    kind         text NOT NULL,
    ref          text,
    change       uuid REFERENCES rookery.change_requests (id) ON DELETE CASCADE,
    input        jsonb NOT NULL,
    by           text NOT NULL,
    state        text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'succeeded', 'failed')),
    message      text,
    at           timestamptz NOT NULL DEFAULT now(),
    resolved_at  timestamptz
);

CREATE INDEX source_invocations_pending ON rookery.source_invocations (namespace, at) WHERE state = 'pending';

-- The timeline. seq is taken under a transaction-wide advisory lock, so
-- its order is the order of commits and a watch after a seq misses none.
CREATE TABLE rookery.source_events (
    seq         bigint PRIMARY KEY,
    repository  uuid NOT NULL REFERENCES rookery.repositories (id) ON DELETE CASCADE,
    kind        text NOT NULL,
    ref         text,
    change      uuid REFERENCES rookery.change_requests (id) ON DELETE CASCADE,
    event       text NOT NULL,
    namespace   text NOT NULL,
    actor       text NOT NULL,
    summary     text NOT NULL,
    link        text,
    data        jsonb,
    at          timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX source_events_repository ON rookery.source_events (repository, seq);
CREATE INDEX source_events_change ON rookery.source_events (change, seq) WHERE change IS NOT NULL;

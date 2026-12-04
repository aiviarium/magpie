-- Issues of spaces with a key, such as projects and teams (rookery.issues).
-- An issue's resource is issue://<32 hex>, in its space's, so the space's
-- grants reach it; the platform keeps rookery.parents in step.

-- The last number given in each space: numbers are never reused.
CREATE TABLE rookery.issue_counters (
    space_id uuid PRIMARY KEY REFERENCES rookery.spaces (id) ON DELETE CASCADE,
    last     bigint NOT NULL DEFAULT 0
);

CREATE TABLE rookery.issue_labels (
    id          uuid PRIMARY KEY,
    space_id    uuid NOT NULL REFERENCES rookery.spaces (id) ON DELETE CASCADE,
    name        text NOT NULL CHECK (name <> ''),
    color       text NOT NULL DEFAULT '',
    description text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX issue_labels_name ON rookery.issue_labels (space_id, lower(name));

-- A cycle runs from starts to the day before ends.
CREATE TABLE rookery.issue_cycles (
    id       uuid PRIMARY KEY,
    space_id uuid NOT NULL REFERENCES rookery.spaces (id) ON DELETE CASCADE,
    number   integer NOT NULL,
    name     text NOT NULL DEFAULT '',
    starts   date NOT NULL,
    ends     date NOT NULL,
    CHECK (ends > starts),
    UNIQUE (space_id, number)
);

-- state is the id of a state of the space's workflow (the setting
-- rookery.issues.states); category is that state's, kept so filters and
-- the dates below don't need the setting. rank orders the space's issues
-- by hand, compared byte by byte.
CREATE TABLE rookery.issues (
    id           uuid PRIMARY KEY,
    space_id     uuid NOT NULL REFERENCES rookery.spaces (id) ON DELETE CASCADE,
    number       bigint NOT NULL,
    title        text NOT NULL CHECK (title <> ''),
    state        text NOT NULL,
    category     text NOT NULL CHECK (category IN ('backlog', 'unstarted', 'started', 'completed', 'canceled')),
    priority     smallint NOT NULL DEFAULT 0 CHECK (priority BETWEEN 0 AND 4),
    estimate     double precision,
    due          date,
    cycle        uuid REFERENCES rookery.issue_cycles (id) ON DELETE SET NULL,
    parent       uuid REFERENCES rookery.issues (id) ON DELETE SET NULL,
    rank         text COLLATE "C" NOT NULL,
    description  uuid,
    created_by   text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    started_at   timestamptz,
    completed_at timestamptz,
    canceled_at  timestamptz,
    CHECK (parent IS DISTINCT FROM id),
    UNIQUE (space_id, number)
);
CREATE INDEX issues_rank ON rookery.issues (space_id, rank, id);
CREATE INDEX issues_parent ON rookery.issues (parent) WHERE parent IS NOT NULL;
CREATE INDEX issues_cycle ON rookery.issues (cycle) WHERE cycle IS NOT NULL;

CREATE TABLE rookery.issue_assignees (
    issue     uuid NOT NULL REFERENCES rookery.issues (id) ON DELETE CASCADE,
    principal text NOT NULL,
    PRIMARY KEY (issue, principal)
);
CREATE INDEX issue_assignees_principal ON rookery.issue_assignees (principal);

CREATE TABLE rookery.issue_label_links (
    issue uuid NOT NULL REFERENCES rookery.issues (id) ON DELETE CASCADE,
    label uuid NOT NULL REFERENCES rookery.issue_labels (id) ON DELETE CASCADE,
    PRIMARY KEY (issue, label)
);
CREATE INDEX issue_label_links_label ON rookery.issue_label_links (label);

-- blocks and duplicates go from issue to other; related is kept once,
-- from the smaller id.
CREATE TABLE rookery.issue_relations (
    issue      uuid NOT NULL REFERENCES rookery.issues (id) ON DELETE CASCADE,
    other      uuid NOT NULL REFERENCES rookery.issues (id) ON DELETE CASCADE,
    kind       text NOT NULL CHECK (kind IN ('blocks', 'related', 'duplicates')),
    created_by text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (issue <> other),
    CHECK (kind <> 'related' OR issue < other),
    PRIMARY KEY (issue, other, kind)
);
CREATE INDEX issue_relations_other ON rookery.issue_relations (other);

-- Who is told of an issue's changes.
CREATE TABLE rookery.issue_subscribers (
    issue     uuid NOT NULL REFERENCES rookery.issues (id) ON DELETE CASCADE,
    principal text NOT NULL,
    PRIMARY KEY (issue, principal)
);

CREATE TABLE rookery.issue_comments (
    id         uuid PRIMARY KEY,
    issue      uuid NOT NULL REFERENCES rookery.issues (id) ON DELETE CASCADE,
    parent     uuid REFERENCES rookery.issue_comments (id) ON DELETE CASCADE,
    body       text NOT NULL CHECK (body <> ''),
    created_by text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    edited_at  timestamptz
);
CREATE INDEX issue_comments_issue ON rookery.issue_comments (issue, created_at);

-- What happened to issues, in the order it was committed: writers take
-- the lock issues.ActivityLock first, so a watch that reads after the
-- last seq it saw misses nothing. A deleted issue keeps its last entry
-- (kind deleted), so watches learn of it.
CREATE TABLE rookery.issue_activity (
    seq      bigserial PRIMARY KEY,
    issue    uuid NOT NULL,
    space_id uuid NOT NULL,
    at       timestamptz NOT NULL DEFAULT now(),
    by       text NOT NULL,
    kind     text NOT NULL,
    old      jsonb,
    new      jsonb
);
CREATE INDEX issue_activity_issue ON rookery.issue_activity (issue, seq);

-- Saved filters. filter, sort and display are kept as the client gave
-- them, as JSON.
CREATE TABLE rookery.issue_views (
    id         uuid PRIMARY KEY,
    space_id   uuid NOT NULL REFERENCES rookery.spaces (id) ON DELETE CASCADE,
    owner      text NOT NULL,
    shared     boolean NOT NULL DEFAULT false,
    name       text NOT NULL CHECK (name <> ''),
    filter     jsonb NOT NULL DEFAULT '{}',
    sort       text NOT NULL DEFAULT '',
    display    jsonb NOT NULL DEFAULT '{}',
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX issue_views_space ON rookery.issue_views (space_id);

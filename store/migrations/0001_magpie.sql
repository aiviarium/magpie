-- Magpie's schema, in one file: what the platform's migrations had built
-- by the time it became Magpie, with apps in place of plugins and folder
-- sources on a facet. Later changes are new numbered files.

CREATE FUNCTION magpie.notify_changes() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('magpie_changes', TG_TABLE_NAME);
    RETURN NULL;
END $$;

CREATE FUNCTION magpie.signal_access() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('magpie_signals', 'access');
    RETURN NULL;
END $$;

CREATE FUNCTION magpie.signal_audit() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('magpie_signals', 'audit');
    RETURN NULL;
END $$;

CREATE FUNCTION magpie.signal_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('magpie_signals', 'data:' || NEW.app || '/' || NEW.collection);
    RETURN NULL;
END $$;

CREATE FUNCTION magpie.signal_inbox() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('magpie_signals', 'notify:' || NEW.recipient);
    RETURN NULL;
END $$;

CREATE FUNCTION magpie.signal_job() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM pg_notify('magpie_signals', 'job:' || replace(NEW.id::text, '-', ''));
    IF NEW.state = 'queued' THEN
        PERFORM pg_notify('magpie_signals', 'jobs');
    END IF;
    RETURN NULL;
END $$;

CREATE FUNCTION magpie.signal_topic() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM pg_notify('magpie_signals', 'topic:' || OLD.topic);
    ELSE
        PERFORM pg_notify('magpie_signals', 'topic:' || NEW.topic);
    END IF;
    RETURN NULL;
END $$;

CREATE TABLE magpie.audit (
    seq bigint NOT NULL,
    at timestamp with time zone DEFAULT now() NOT NULL,
    actor text NOT NULL,
    via text,
    action text NOT NULL,
    subject text,
    details jsonb DEFAULT '{}'::jsonb NOT NULL,
    outcome jsonb
);

CREATE SEQUENCE magpie.audit_seq_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE magpie.audit_seq_seq OWNED BY magpie.audit.seq;

CREATE TABLE magpie.blobs (
    id uuid NOT NULL,
    sha256 bytea NOT NULL,
    size bigint NOT NULL,
    content_type text NOT NULL,
    name text NOT NULL,
    created_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT blobs_size_check CHECK ((size >= 0))
);

CREATE TABLE magpie.change_comments (
    id uuid NOT NULL,
    change uuid NOT NULL,
    author text NOT NULL,
    body text NOT NULL,
    path text,
    line bigint,
    revision text,
    verdict text,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.change_counter (
    singleton boolean DEFAULT true NOT NULL,
    seq bigint DEFAULT 0 NOT NULL,
    trimmed_through bigint DEFAULT 0 NOT NULL,
    CONSTRAINT change_counter_singleton_check CHECK (singleton)
);

CREATE TABLE magpie.change_requests (
    id uuid NOT NULL,
    repository uuid NOT NULL,
    number bigint NOT NULL,
    title text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    author text NOT NULL,
    source text NOT NULL,
    target text NOT NULL,
    source_revision text,
    state text NOT NULL,
    category text NOT NULL,
    draft boolean DEFAULT false NOT NULL,
    external_system text,
    external_id text,
    external_url text,
    merged_revision text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    closed_at timestamp with time zone,
    CONSTRAINT change_requests_category_check CHECK ((category = ANY (ARRAY['open'::text, 'merged'::text, 'closed'::text])))
);

CREATE TABLE magpie.change_reviewers (
    change uuid NOT NULL,
    principal text NOT NULL,
    requested boolean DEFAULT false NOT NULL,
    verdict text,
    at timestamp with time zone,
    CONSTRAINT change_reviewers_verdict_check CHECK ((verdict = ANY (ARRAY['approved'::text, 'changesRequested'::text, 'commented'::text])))
);

CREATE TABLE magpie.changes (
    seq bigint NOT NULL,
    app text NOT NULL,
    collection text NOT NULL,
    id uuid NOT NULL,
    op text NOT NULL,
    rev bigint NOT NULL,
    space_id uuid,
    user_id uuid,
    by text NOT NULL,
    at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT changes_op_check CHECK ((op = ANY (ARRAY['insert'::text, 'update'::text, 'delete'::text, 'restore'::text, 'purge'::text])))
);

CREATE TABLE magpie.conversation_members (
    conversation uuid NOT NULL,
    principal text NOT NULL,
    joined_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.conversations (
    id uuid NOT NULL,
    kind text NOT NULL,
    space_id uuid,
    name text DEFAULT ''::text NOT NULL,
    topic text DEFAULT ''::text NOT NULL,
    pair text,
    archived boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by text NOT NULL,
    last_seq bigint DEFAULT 0 NOT NULL,
    last_at timestamp with time zone,
    version bigint DEFAULT 0 NOT NULL,
    CONSTRAINT conversations_check CHECK (((kind = 'channel'::text) = (space_id IS NOT NULL))),
    CONSTRAINT conversations_kind_check CHECK ((kind = ANY (ARRAY['channel'::text, 'direct'::text, 'group'::text])))
);

CREATE TABLE magpie.dead_letters (
    topic text NOT NULL,
    subscription text NOT NULL,
    seq bigint NOT NULL,
    attempts integer NOT NULL,
    failure jsonb NOT NULL,
    retry boolean DEFAULT false NOT NULL,
    at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.document_updates (
    document_id uuid NOT NULL,
    seq bigint NOT NULL,
    data bytea NOT NULL,
    actor text,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.document_versions (
    id uuid NOT NULL,
    document_id uuid NOT NULL,
    kind text NOT NULL,
    name text,
    data bytea NOT NULL,
    created_by text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT document_versions_kind_check CHECK ((kind = ANY (ARRAY['auto'::text, 'named'::text, 'restore'::text])))
);

CREATE TABLE magpie.documents (
    id uuid NOT NULL,
    parent text NOT NULL,
    space_id uuid,
    title text DEFAULT ''::text NOT NULL,
    content_title text DEFAULT ''::text NOT NULL,
    search_text text DEFAULT ''::text NOT NULL,
    mentions text[] DEFAULT '{}'::text[] NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_by text,
    snapshot bytea,
    snapshot_seq bigint DEFAULT 0 NOT NULL,
    indexed_at timestamp with time zone,
    rank text NOT NULL COLLATE pg_catalog."C",
    CONSTRAINT documents_parent_check CHECK ((parent <> ''::text))
);

CREATE TABLE magpie.entities (
    scheme text NOT NULL,
    id text NOT NULL,
    uri text GENERATED ALWAYS AS (((scheme || '://'::text) || id)) STORED,
    namespace text NOT NULL,
    title text DEFAULT ''::text NOT NULL,
    subtitle text,
    icon text,
    space_id uuid,
    parent text,
    private boolean DEFAULT false NOT NULL,
    owner text,
    search_text text DEFAULT ''::text NOT NULL,
    search tsvector DEFAULT ''::tsvector NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.entity_aliases (
    uri text NOT NULL,
    target text NOT NULL,
    namespace text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.grants (
    resource text NOT NULL,
    principal text NOT NULL,
    level smallint NOT NULL,
    created_by text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT grants_level_check CHECK (((level >= 1) AND (level <= 3)))
);

CREATE TABLE magpie.group_members (
    group_id uuid NOT NULL,
    user_id uuid NOT NULL
);

CREATE TABLE magpie.groups (
    id uuid NOT NULL,
    name text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    builtin boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.history (
    id bigint NOT NULL,
    app text NOT NULL,
    collection text NOT NULL,
    row_id uuid NOT NULL,
    rev bigint NOT NULL,
    op text NOT NULL,
    changes jsonb NOT NULL,
    principal text NOT NULL,
    at timestamp with time zone DEFAULT now() NOT NULL
);

ALTER TABLE magpie.history ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME magpie.history_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

CREATE TABLE magpie.idempotency (
    scope text NOT NULL,
    key text NOT NULL,
    request_hash text NOT NULL,
    response jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL
);

CREATE TABLE magpie.issue_activity (
    seq bigint NOT NULL,
    issue uuid NOT NULL,
    space_id uuid NOT NULL,
    at timestamp with time zone DEFAULT now() NOT NULL,
    by text NOT NULL,
    kind text NOT NULL,
    old jsonb,
    new jsonb
);

CREATE SEQUENCE magpie.issue_activity_seq_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE magpie.issue_activity_seq_seq OWNED BY magpie.issue_activity.seq;

CREATE TABLE magpie.issue_assignees (
    issue uuid NOT NULL,
    principal text NOT NULL
);

CREATE TABLE magpie.issue_comments (
    id uuid NOT NULL,
    issue uuid NOT NULL,
    parent uuid,
    body text NOT NULL,
    created_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    edited_at timestamp with time zone,
    CONSTRAINT issue_comments_body_check CHECK ((body <> ''::text))
);

CREATE TABLE magpie.issue_counters (
    space_id uuid NOT NULL,
    last bigint DEFAULT 0 NOT NULL
);

CREATE TABLE magpie.issue_cycles (
    id uuid NOT NULL,
    space_id uuid NOT NULL,
    number integer NOT NULL,
    name text DEFAULT ''::text NOT NULL,
    starts date NOT NULL,
    ends date NOT NULL,
    CONSTRAINT issue_cycles_check CHECK ((ends > starts))
);

CREATE TABLE magpie.issue_label_links (
    issue uuid NOT NULL,
    label uuid NOT NULL
);

CREATE TABLE magpie.issue_labels (
    id uuid NOT NULL,
    space_id uuid NOT NULL,
    name text NOT NULL,
    color text DEFAULT ''::text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT issue_labels_name_check CHECK ((name <> ''::text))
);

CREATE TABLE magpie.issue_relations (
    issue uuid NOT NULL,
    other uuid NOT NULL,
    kind text NOT NULL,
    created_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT issue_relations_check CHECK ((issue <> other)),
    CONSTRAINT issue_relations_check1 CHECK (((kind <> 'related'::text) OR (issue < other))),
    CONSTRAINT issue_relations_kind_check CHECK ((kind = ANY (ARRAY['blocks'::text, 'related'::text, 'duplicates'::text])))
);

CREATE TABLE magpie.issue_subscribers (
    issue uuid NOT NULL,
    principal text NOT NULL
);

CREATE TABLE magpie.issue_views (
    id uuid NOT NULL,
    space_id uuid NOT NULL,
    owner text NOT NULL,
    shared boolean DEFAULT false NOT NULL,
    name text NOT NULL,
    filter jsonb DEFAULT '{}'::jsonb NOT NULL,
    sort text DEFAULT ''::text NOT NULL,
    display jsonb DEFAULT '{}'::jsonb NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT issue_views_name_check CHECK ((name <> ''::text))
);

CREATE TABLE magpie.issues (
    id uuid NOT NULL,
    space_id uuid NOT NULL,
    number bigint NOT NULL,
    title text NOT NULL,
    state text NOT NULL,
    category text NOT NULL,
    priority smallint DEFAULT 0 NOT NULL,
    estimate double precision,
    due date,
    cycle uuid,
    parent uuid,
    rank text NOT NULL COLLATE pg_catalog."C",
    description uuid,
    created_by text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    completed_at timestamp with time zone,
    canceled_at timestamp with time zone,
    CONSTRAINT issues_category_check CHECK ((category = ANY (ARRAY['backlog'::text, 'unstarted'::text, 'started'::text, 'completed'::text, 'canceled'::text]))),
    CONSTRAINT issues_check CHECK ((parent IS DISTINCT FROM id)),
    CONSTRAINT issues_priority_check CHECK (((priority >= 0) AND (priority <= 4))),
    CONSTRAINT issues_title_check CHECK ((title <> ''::text))
);

CREATE TABLE magpie.job_log (
    job_id uuid NOT NULL,
    seq bigint NOT NULL,
    at timestamp with time zone DEFAULT now() NOT NULL,
    attempt integer NOT NULL,
    level text NOT NULL,
    text text NOT NULL,
    fields jsonb,
    CONSTRAINT job_log_level_check CHECK ((level = ANY (ARRAY['debug'::text, 'info'::text, 'warn'::text, 'error'::text])))
);

CREATE TABLE magpie.jobs (
    id uuid NOT NULL,
    kind text NOT NULL,
    subject text,
    params jsonb DEFAULT '{}'::jsonb NOT NULL,
    state text NOT NULL,
    attempt integer DEFAULT 0 NOT NULL,
    max_attempts integer NOT NULL,
    run_after timestamp with time zone DEFAULT now() NOT NULL,
    fence bigint DEFAULT 0 NOT NULL,
    claimed_by text,
    claimed_until timestamp with time zone,
    cancel_requested boolean DEFAULT false NOT NULL,
    progress jsonb,
    result jsonb,
    failure jsonb,
    log_size bigint DEFAULT 0 NOT NULL,
    idempotency_key text,
    created_by text NOT NULL,
    parent uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    CONSTRAINT jobs_max_attempts_check CHECK (((max_attempts >= 1) AND (max_attempts <= 100))),
    CONSTRAINT jobs_state_check CHECK ((state = ANY (ARRAY['queued'::text, 'running'::text, 'succeeded'::text, 'failed'::text, 'cancelled'::text])))
);

CREATE TABLE magpie.leases (
    name text NOT NULL,
    holder text,
    fence bigint NOT NULL,
    expires_at timestamp with time zone
);

CREATE SEQUENCE magpie.message_change_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

CREATE TABLE magpie.message_changes (
    conversation uuid NOT NULL,
    seq bigint NOT NULL,
    kind text NOT NULL,
    message uuid,
    principal text,
    at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT message_changes_kind_check CHECK ((kind = ANY (ARRAY['message'::text, 'removed'::text, 'conversation'::text, 'read'::text])))
);

CREATE TABLE magpie.message_reactions (
    message uuid NOT NULL,
    emoji text NOT NULL,
    principal text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.message_reads (
    conversation uuid NOT NULL,
    principal text NOT NULL,
    read_seq bigint DEFAULT 0 NOT NULL
);

CREATE TABLE magpie.messages (
    id uuid NOT NULL,
    conversation uuid NOT NULL,
    seq bigint NOT NULL,
    thread uuid,
    author text NOT NULL,
    body text NOT NULL,
    attachments jsonb DEFAULT '[]'::jsonb NOT NULL,
    mentions text[] DEFAULT '{}'::text[] NOT NULL,
    replies integer DEFAULT 0 NOT NULL,
    last_reply_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    edited_at timestamp with time zone,
    deleted boolean DEFAULT false NOT NULL,
    version bigint NOT NULL
);

CREATE TABLE magpie.notification_prefs (
    recipient text NOT NULL,
    kind text NOT NULL,
    muted boolean NOT NULL,
    native boolean NOT NULL
);

CREATE TABLE magpie.notifications (
    id uuid NOT NULL,
    recipient text NOT NULL,
    kind text NOT NULL,
    title text NOT NULL,
    body text DEFAULT ''::text NOT NULL,
    link text DEFAULT ''::text NOT NULL,
    data jsonb DEFAULT '{}'::jsonb NOT NULL,
    actions jsonb DEFAULT '[]'::jsonb NOT NULL,
    sender text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    read_at timestamp with time zone,
    answer text,
    answered_at timestamp with time zone
);

CREATE TABLE magpie.owners (
    resource text NOT NULL,
    principal text NOT NULL
);

CREATE TABLE magpie.parents (
    resource text NOT NULL,
    parent text NOT NULL
);

CREATE TABLE magpie.app_schemas (
    app text NOT NULL,
    version bigint DEFAULT 0 NOT NULL,
    collections jsonb DEFAULT '[]'::jsonb NOT NULL,
    installed boolean DEFAULT true NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.refs (
    src text NOT NULL,
    field text DEFAULT ''::text NOT NULL,
    dst text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.repositories (
    id uuid NOT NULL,
    name text NOT NULL,
    space_id uuid,
    provider text NOT NULL,
    locator text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by text NOT NULL,
    last_change bigint DEFAULT 0 NOT NULL
);

CREATE TABLE magpie.secrets (
    namespace text NOT NULL,
    owner text NOT NULL,
    name text NOT NULL,
    sealed bytea NOT NULL,
    updated_by text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT secrets_name_check CHECK ((name <> ''::text)),
    CONSTRAINT secrets_namespace_check CHECK ((namespace <> ''::text))
);

CREATE TABLE magpie.sequences (
    app text NOT NULL,
    collection text NOT NULL,
    field text NOT NULL,
    scope_key text DEFAULT ''::text NOT NULL,
    value bigint NOT NULL
);

CREATE TABLE magpie.setting_decls (
    namespace text NOT NULL,
    key text NOT NULL,
    decl jsonb NOT NULL
);

CREATE TABLE magpie.setting_values (
    namespace text NOT NULL,
    key text NOT NULL,
    scope text NOT NULL,
    value jsonb,
    sealed bytea,
    updated_by text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    subject text DEFAULT ''::text NOT NULL,
    locked boolean DEFAULT false NOT NULL,
    CONSTRAINT setting_values_check2 CHECK (((value IS NULL) <> (sealed IS NULL))),
    CONSTRAINT setting_values_lock_check CHECK (((NOT locked) OR (scope = ANY (ARRAY['default'::text, 'global'::text, 'host'::text, 'space'::text])))),
    CONSTRAINT setting_values_scope_check CHECK ((scope = ANY (ARRAY['default'::text, 'global'::text, 'host'::text, 'space'::text, 'user'::text, 'member'::text]))),
    CONSTRAINT setting_values_subject_check CHECK (((scope = ANY (ARRAY['default'::text, 'global'::text])) = (subject = ''::text)))
);

CREATE TABLE magpie.source_actions (
    namespace text NOT NULL,
    id text NOT NULL,
    label text NOT NULL,
    help text,
    applies_to text[] NOT NULL,
    repositories uuid[] DEFAULT '{}'::uuid[] NOT NULL,
    categories text[] DEFAULT '{}'::text[] NOT NULL,
    abilities text[] DEFAULT '{}'::text[] NOT NULL,
    form jsonb DEFAULT '[]'::jsonb NOT NULL,
    confirm text,
    grp text,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.source_events (
    seq bigint NOT NULL,
    repository uuid NOT NULL,
    kind text NOT NULL,
    ref text,
    change uuid,
    event text NOT NULL,
    namespace text NOT NULL,
    actor text NOT NULL,
    summary text NOT NULL,
    link text,
    data jsonb,
    at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.source_invocations (
    id uuid NOT NULL,
    namespace text NOT NULL,
    action text NOT NULL,
    repository uuid NOT NULL,
    kind text NOT NULL,
    ref text,
    change uuid,
    input jsonb NOT NULL,
    by text NOT NULL,
    state text DEFAULT 'pending'::text NOT NULL,
    message text,
    at timestamp with time zone DEFAULT now() NOT NULL,
    resolved_at timestamp with time zone,
    CONSTRAINT source_invocations_state_check CHECK ((state = ANY (ARRAY['pending'::text, 'succeeded'::text, 'failed'::text])))
);

CREATE TABLE magpie.source_statuses (
    repository uuid NOT NULL,
    target_key text NOT NULL,
    kind text NOT NULL,
    ref text,
    change uuid,
    namespace text NOT NULL,
    name text NOT NULL,
    state text NOT NULL,
    summary text NOT NULL,
    details_url text,
    log text,
    data jsonb,
    by text NOT NULL,
    at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE magpie.space_kinds (
    app text NOT NULL,
    kind text NOT NULL,
    label text NOT NULL,
    description text
);

CREATE TABLE magpie.space_sources (
    id uuid NOT NULL,
    space_id uuid NOT NULL,
    kind text NOT NULL,
    label text,
    repository_id uuid,
    facet text,
    path text,
    uri text,
    "position" integer NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by text NOT NULL,
    CONSTRAINT space_sources_check CHECK (((kind = 'repository'::text) = (repository_id IS NOT NULL))),
    CONSTRAINT space_sources_check1 CHECK (((kind = 'folder'::text) = ((facet IS NOT NULL) AND (path IS NOT NULL)))),
    CONSTRAINT space_sources_check2 CHECK (((kind = 'document'::text) = (uri IS NOT NULL))),
    CONSTRAINT space_sources_kind_check CHECK ((kind = ANY (ARRAY['repository'::text, 'folder'::text, 'document'::text]))),
    CONSTRAINT space_sources_label_check CHECK ((label <> ''::text))
);

CREATE TABLE magpie.spaces (
    id uuid NOT NULL,
    slug text NOT NULL,
    name text NOT NULL,
    kind text NOT NULL,
    owner text NOT NULL,
    personal boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    parent uuid,
    description text DEFAULT ''::text NOT NULL,
    archived boolean DEFAULT false NOT NULL,
    key text,
    CONSTRAINT spaces_key_form CHECK ((key ~ '^[A-Z][A-Z0-9]{1,9}$'::text)),
    CONSTRAINT spaces_parent_not_self CHECK ((parent IS DISTINCT FROM id)),
    CONSTRAINT spaces_slug_check CHECK ((slug <> ''::text))
);

CREATE TABLE magpie.storage (
    namespace text NOT NULL,
    scope text NOT NULL,
    owner text NOT NULL,
    key text NOT NULL,
    value jsonb NOT NULL,
    revision bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT storage_scope_check CHECK ((scope = ANY (ARRAY['global'::text, 'space'::text, 'user'::text])))
);

CREATE TABLE magpie.topic_messages (
    seq bigint NOT NULL,
    topic text NOT NULL,
    payload jsonb NOT NULL,
    published_by text NOT NULL,
    published_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE SEQUENCE magpie.topic_messages_seq_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE magpie.topic_messages_seq_seq OWNED BY magpie.topic_messages.seq;

CREATE TABLE magpie.topic_subscriptions (
    topic text NOT NULL,
    subscription text NOT NULL,
    acked bigint NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    not_before timestamp with time zone
);

CREATE TABLE magpie.users (
    id uuid NOT NULL,
    principal text NOT NULL,
    name text NOT NULL,
    email text,
    disabled boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_seen_at timestamp with time zone,
    login text,
    handle text,
    pronouns text DEFAULT ''::text NOT NULL,
    avatar uuid,
    CONSTRAINT users_principal_check CHECK ((principal ~~ 'user:_%'::text))
);

ALTER TABLE ONLY magpie.audit ALTER COLUMN seq SET DEFAULT nextval('magpie.audit_seq_seq'::regclass);

ALTER TABLE ONLY magpie.issue_activity ALTER COLUMN seq SET DEFAULT nextval('magpie.issue_activity_seq_seq'::regclass);

ALTER TABLE ONLY magpie.topic_messages ALTER COLUMN seq SET DEFAULT nextval('magpie.topic_messages_seq_seq'::regclass);

ALTER TABLE ONLY magpie.audit
    ADD CONSTRAINT audit_pkey PRIMARY KEY (seq);

ALTER TABLE ONLY magpie.blobs
    ADD CONSTRAINT blobs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.change_comments
    ADD CONSTRAINT change_comments_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.change_counter
    ADD CONSTRAINT change_counter_pkey PRIMARY KEY (singleton);

ALTER TABLE ONLY magpie.change_requests
    ADD CONSTRAINT change_requests_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.change_requests
    ADD CONSTRAINT change_requests_repository_external_system_external_id_key UNIQUE (repository, external_system, external_id);

ALTER TABLE ONLY magpie.change_requests
    ADD CONSTRAINT change_requests_repository_number_key UNIQUE (repository, number);

ALTER TABLE ONLY magpie.change_reviewers
    ADD CONSTRAINT change_reviewers_pkey PRIMARY KEY (change, principal);

ALTER TABLE ONLY magpie.changes
    ADD CONSTRAINT changes_pkey PRIMARY KEY (seq);

ALTER TABLE ONLY magpie.conversation_members
    ADD CONSTRAINT conversation_members_pkey PRIMARY KEY (conversation, principal);

ALTER TABLE ONLY magpie.conversations
    ADD CONSTRAINT conversations_pair_key UNIQUE (pair);

ALTER TABLE ONLY magpie.conversations
    ADD CONSTRAINT conversations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.dead_letters
    ADD CONSTRAINT dead_letters_pkey PRIMARY KEY (topic, subscription, seq);

ALTER TABLE ONLY magpie.document_updates
    ADD CONSTRAINT document_updates_pkey PRIMARY KEY (document_id, seq);

ALTER TABLE ONLY magpie.document_versions
    ADD CONSTRAINT document_versions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.documents
    ADD CONSTRAINT documents_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.entities
    ADD CONSTRAINT entities_pkey PRIMARY KEY (scheme, id);

ALTER TABLE ONLY magpie.entity_aliases
    ADD CONSTRAINT entity_aliases_pkey PRIMARY KEY (uri);

ALTER TABLE ONLY magpie.grants
    ADD CONSTRAINT grants_pkey PRIMARY KEY (resource, principal);

ALTER TABLE ONLY magpie.group_members
    ADD CONSTRAINT group_members_pkey PRIMARY KEY (group_id, user_id);

ALTER TABLE ONLY magpie.groups
    ADD CONSTRAINT groups_name_key UNIQUE (name);

ALTER TABLE ONLY magpie.groups
    ADD CONSTRAINT groups_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.history
    ADD CONSTRAINT history_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.idempotency
    ADD CONSTRAINT idempotency_pkey PRIMARY KEY (scope, key);

ALTER TABLE ONLY magpie.issue_activity
    ADD CONSTRAINT issue_activity_pkey PRIMARY KEY (seq);

ALTER TABLE ONLY magpie.issue_assignees
    ADD CONSTRAINT issue_assignees_pkey PRIMARY KEY (issue, principal);

ALTER TABLE ONLY magpie.issue_comments
    ADD CONSTRAINT issue_comments_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.issue_counters
    ADD CONSTRAINT issue_counters_pkey PRIMARY KEY (space_id);

ALTER TABLE ONLY magpie.issue_cycles
    ADD CONSTRAINT issue_cycles_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.issue_cycles
    ADD CONSTRAINT issue_cycles_space_id_number_key UNIQUE (space_id, number);

ALTER TABLE ONLY magpie.issue_label_links
    ADD CONSTRAINT issue_label_links_pkey PRIMARY KEY (issue, label);

ALTER TABLE ONLY magpie.issue_labels
    ADD CONSTRAINT issue_labels_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.issue_relations
    ADD CONSTRAINT issue_relations_pkey PRIMARY KEY (issue, other, kind);

ALTER TABLE ONLY magpie.issue_subscribers
    ADD CONSTRAINT issue_subscribers_pkey PRIMARY KEY (issue, principal);

ALTER TABLE ONLY magpie.issue_views
    ADD CONSTRAINT issue_views_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.issues
    ADD CONSTRAINT issues_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.issues
    ADD CONSTRAINT issues_space_id_number_key UNIQUE (space_id, number);

ALTER TABLE ONLY magpie.job_log
    ADD CONSTRAINT job_log_pkey PRIMARY KEY (job_id, seq);

ALTER TABLE ONLY magpie.jobs
    ADD CONSTRAINT jobs_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.leases
    ADD CONSTRAINT leases_pkey PRIMARY KEY (name);

ALTER TABLE ONLY magpie.message_changes
    ADD CONSTRAINT message_changes_pkey PRIMARY KEY (conversation, seq);

ALTER TABLE ONLY magpie.message_reactions
    ADD CONSTRAINT message_reactions_pkey PRIMARY KEY (message, emoji, principal);

ALTER TABLE ONLY magpie.message_reads
    ADD CONSTRAINT message_reads_pkey PRIMARY KEY (conversation, principal);

ALTER TABLE ONLY magpie.messages
    ADD CONSTRAINT messages_conversation_seq_key UNIQUE (conversation, seq);

ALTER TABLE ONLY magpie.messages
    ADD CONSTRAINT messages_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.notification_prefs
    ADD CONSTRAINT notification_prefs_pkey PRIMARY KEY (recipient, kind);

ALTER TABLE ONLY magpie.notifications
    ADD CONSTRAINT notifications_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.owners
    ADD CONSTRAINT owners_pkey PRIMARY KEY (resource);

ALTER TABLE ONLY magpie.parents
    ADD CONSTRAINT parents_pkey PRIMARY KEY (resource);

ALTER TABLE ONLY magpie.app_schemas
    ADD CONSTRAINT app_schemas_pkey PRIMARY KEY (app);

ALTER TABLE ONLY magpie.refs
    ADD CONSTRAINT refs_pkey PRIMARY KEY (src, field, dst);

ALTER TABLE ONLY magpie.repositories
    ADD CONSTRAINT repositories_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.repositories
    ADD CONSTRAINT repositories_provider_locator_key UNIQUE (provider, locator);

ALTER TABLE ONLY magpie.secrets
    ADD CONSTRAINT secrets_pkey PRIMARY KEY (namespace, owner, name);

ALTER TABLE ONLY magpie.sequences
    ADD CONSTRAINT sequences_pkey PRIMARY KEY (app, collection, field, scope_key);

ALTER TABLE ONLY magpie.setting_decls
    ADD CONSTRAINT setting_decls_pkey PRIMARY KEY (namespace, key);

ALTER TABLE ONLY magpie.source_actions
    ADD CONSTRAINT source_actions_pkey PRIMARY KEY (namespace, id);

ALTER TABLE ONLY magpie.source_events
    ADD CONSTRAINT source_events_pkey PRIMARY KEY (seq);

ALTER TABLE ONLY magpie.source_invocations
    ADD CONSTRAINT source_invocations_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.source_statuses
    ADD CONSTRAINT source_statuses_pkey PRIMARY KEY (repository, target_key, namespace, name);

ALTER TABLE ONLY magpie.space_kinds
    ADD CONSTRAINT space_kinds_pkey PRIMARY KEY (app, kind);

ALTER TABLE ONLY magpie.space_sources
    ADD CONSTRAINT space_sources_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.spaces
    ADD CONSTRAINT spaces_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.spaces
    ADD CONSTRAINT spaces_slug_key UNIQUE (slug);

ALTER TABLE ONLY magpie.storage
    ADD CONSTRAINT storage_pkey PRIMARY KEY (namespace, scope, owner, key);

ALTER TABLE ONLY magpie.topic_messages
    ADD CONSTRAINT topic_messages_pkey PRIMARY KEY (seq);

ALTER TABLE ONLY magpie.topic_subscriptions
    ADD CONSTRAINT topic_subscriptions_pkey PRIMARY KEY (topic, subscription);

ALTER TABLE ONLY magpie.users
    ADD CONSTRAINT users_pkey PRIMARY KEY (id);

ALTER TABLE ONLY magpie.users
    ADD CONSTRAINT users_principal_key UNIQUE (principal);

CREATE INDEX audit_action ON magpie.audit USING btree (action, seq DESC);

CREATE INDEX audit_subject ON magpie.audit USING btree (subject, seq DESC) WHERE (subject IS NOT NULL);

CREATE INDEX blobs_sha256 ON magpie.blobs USING btree (sha256);

CREATE INDEX change_comments_change ON magpie.change_comments USING btree (change, created_at);

CREATE INDEX change_requests_by_update ON magpie.change_requests USING btree (repository, updated_at DESC, id);

CREATE INDEX change_reviewers_principal ON magpie.change_reviewers USING btree (principal);

CREATE INDEX changes_at ON magpie.changes USING btree (at);

CREATE INDEX changes_collection ON magpie.changes USING btree (app, collection, seq);

CREATE INDEX conversation_members_principal ON magpie.conversation_members USING btree (principal);

CREATE UNIQUE INDEX conversations_channel_name ON magpie.conversations USING btree (space_id, lower(name)) WHERE (kind = 'channel'::text);

CREATE INDEX document_versions_by_document ON magpie.document_versions USING btree (document_id, created_at DESC);

CREATE INDEX documents_by_parent ON magpie.documents USING btree (parent, rank);

CREATE INDEX entities_parent ON magpie.entities USING btree (parent);

CREATE INDEX entities_search ON magpie.entities USING gin (search);

CREATE INDEX entities_space ON magpie.entities USING btree (space_id);

CREATE INDEX entities_updated ON magpie.entities USING btree (updated_at DESC);

CREATE UNIQUE INDEX entities_uri ON magpie.entities USING btree (uri);

CREATE INDEX entity_aliases_target ON magpie.entity_aliases USING btree (target);

CREATE INDEX grants_principal ON magpie.grants USING btree (principal);

CREATE INDEX group_members_user ON magpie.group_members USING btree (user_id);

CREATE INDEX history_row ON magpie.history USING btree (app, collection, row_id, id DESC);

CREATE INDEX idempotency_expires ON magpie.idempotency USING btree (expires_at);

CREATE INDEX issue_activity_issue ON magpie.issue_activity USING btree (issue, seq);

CREATE INDEX issue_assignees_principal ON magpie.issue_assignees USING btree (principal);

CREATE INDEX issue_comments_issue ON magpie.issue_comments USING btree (issue, created_at);

CREATE INDEX issue_label_links_label ON magpie.issue_label_links USING btree (label);

CREATE UNIQUE INDEX issue_labels_name ON magpie.issue_labels USING btree (space_id, lower(name));

CREATE INDEX issue_relations_other ON magpie.issue_relations USING btree (other);

CREATE INDEX issue_views_space ON magpie.issue_views USING btree (space_id);

CREATE INDEX issues_cycle ON magpie.issues USING btree (cycle) WHERE (cycle IS NOT NULL);

CREATE INDEX issues_parent ON magpie.issues USING btree (parent) WHERE (parent IS NOT NULL);

CREATE INDEX issues_rank ON magpie.issues USING btree (space_id, rank, id);

CREATE UNIQUE INDEX jobs_idempotency ON magpie.jobs USING btree (kind, idempotency_key) WHERE (idempotency_key IS NOT NULL);

CREATE INDEX jobs_parent ON magpie.jobs USING btree (parent) WHERE (parent IS NOT NULL);

CREATE INDEX jobs_ready ON magpie.jobs USING btree (run_after, id) WHERE (state = 'queued'::text);

CREATE INDEX jobs_running ON magpie.jobs USING btree (claimed_until) WHERE (state = 'running'::text);

CREATE INDEX jobs_subject ON magpie.jobs USING btree (subject, id DESC) WHERE (subject IS NOT NULL);

CREATE INDEX message_changes_at ON magpie.message_changes USING btree (at);

CREATE INDEX message_changes_seq ON magpie.message_changes USING btree (seq);

CREATE INDEX messages_attachments ON magpie.messages USING gin (attachments jsonb_path_ops);

CREATE INDEX messages_created ON magpie.messages USING btree (created_at);

CREATE INDEX messages_thread ON magpie.messages USING btree (thread, seq) WHERE (thread IS NOT NULL);

CREATE INDEX notifications_recipient ON magpie.notifications USING btree (recipient, id DESC);

CREATE INDEX refs_dst ON magpie.refs USING btree (dst);

CREATE INDEX repositories_space ON magpie.repositories USING btree (space_id);

CREATE UNIQUE INDEX setting_values_key ON magpie.setting_values USING btree (namespace, key, scope, subject);

CREATE INDEX source_events_change ON magpie.source_events USING btree (change, seq) WHERE (change IS NOT NULL);

CREATE INDEX source_events_repository ON magpie.source_events USING btree (repository, seq);

CREATE INDEX source_invocations_pending ON magpie.source_invocations USING btree (namespace, at) WHERE (state = 'pending'::text);

CREATE UNIQUE INDEX space_sources_document ON magpie.space_sources USING btree (space_id, uri) WHERE (uri IS NOT NULL);

CREATE UNIQUE INDEX space_sources_folder ON magpie.space_sources USING btree (space_id, facet, path) WHERE (facet IS NOT NULL);

CREATE INDEX space_sources_order ON magpie.space_sources USING btree (space_id, "position");

CREATE UNIQUE INDEX space_sources_repository ON magpie.space_sources USING btree (space_id, repository_id) WHERE (repository_id IS NOT NULL);

CREATE UNIQUE INDEX spaces_key ON magpie.spaces USING btree (key) WHERE (key IS NOT NULL);

CREATE INDEX spaces_parent ON magpie.spaces USING btree (parent) WHERE (parent IS NOT NULL);

CREATE UNIQUE INDEX spaces_personal ON magpie.spaces USING btree (owner) WHERE personal;

CREATE INDEX topic_messages_topic ON magpie.topic_messages USING btree (topic, seq);

CREATE INDEX users_avatar ON magpie.users USING btree (avatar) WHERE (avatar IS NOT NULL);

CREATE INDEX users_email ON magpie.users USING btree (lower(email));

CREATE UNIQUE INDEX users_handle ON magpie.users USING btree (handle) WHERE (handle IS NOT NULL);

CREATE TRIGGER audit_signal AFTER INSERT ON magpie.audit FOR EACH STATEMENT EXECUTE FUNCTION magpie.signal_audit();

CREATE TRIGGER changes_signal AFTER INSERT ON magpie.changes FOR EACH ROW EXECUTE FUNCTION magpie.signal_change();

CREATE TRIGGER dead_letters_signal AFTER INSERT OR DELETE OR UPDATE ON magpie.dead_letters FOR EACH ROW EXECUTE FUNCTION magpie.signal_topic();

CREATE TRIGGER grants_changed AFTER INSERT OR DELETE OR UPDATE ON magpie.grants FOR EACH STATEMENT EXECUTE FUNCTION magpie.notify_changes();

CREATE TRIGGER grants_signal AFTER INSERT OR DELETE OR UPDATE ON magpie.grants FOR EACH STATEMENT EXECUTE FUNCTION magpie.signal_access();

CREATE TRIGGER group_members_signal AFTER INSERT OR DELETE OR UPDATE ON magpie.group_members FOR EACH STATEMENT EXECUTE FUNCTION magpie.signal_access();

CREATE TRIGGER jobs_signal AFTER INSERT OR UPDATE ON magpie.jobs FOR EACH ROW EXECUTE FUNCTION magpie.signal_job();

CREATE TRIGGER notifications_signal AFTER INSERT ON magpie.notifications FOR EACH ROW EXECUTE FUNCTION magpie.signal_inbox();

CREATE TRIGGER owners_changed AFTER INSERT OR DELETE OR UPDATE ON magpie.owners FOR EACH STATEMENT EXECUTE FUNCTION magpie.notify_changes();

CREATE TRIGGER owners_signal AFTER INSERT OR DELETE OR UPDATE ON magpie.owners FOR EACH STATEMENT EXECUTE FUNCTION magpie.signal_access();

CREATE TRIGGER parents_changed AFTER INSERT OR DELETE OR UPDATE ON magpie.parents FOR EACH STATEMENT EXECUTE FUNCTION magpie.notify_changes();

CREATE TRIGGER parents_signal AFTER INSERT OR DELETE OR UPDATE ON magpie.parents FOR EACH STATEMENT EXECUTE FUNCTION magpie.signal_access();

CREATE TRIGGER topic_messages_signal AFTER INSERT ON magpie.topic_messages FOR EACH ROW EXECUTE FUNCTION magpie.signal_topic();

CREATE TRIGGER topic_subscriptions_signal AFTER UPDATE ON magpie.topic_subscriptions FOR EACH ROW EXECUTE FUNCTION magpie.signal_topic();

ALTER TABLE ONLY magpie.change_comments
    ADD CONSTRAINT change_comments_change_fkey FOREIGN KEY (change) REFERENCES magpie.change_requests(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.change_requests
    ADD CONSTRAINT change_requests_repository_fkey FOREIGN KEY (repository) REFERENCES magpie.repositories(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.change_reviewers
    ADD CONSTRAINT change_reviewers_change_fkey FOREIGN KEY (change) REFERENCES magpie.change_requests(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.conversation_members
    ADD CONSTRAINT conversation_members_conversation_fkey FOREIGN KEY (conversation) REFERENCES magpie.conversations(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.dead_letters
    ADD CONSTRAINT dead_letters_seq_fkey FOREIGN KEY (seq) REFERENCES magpie.topic_messages(seq) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.document_updates
    ADD CONSTRAINT document_updates_document_id_fkey FOREIGN KEY (document_id) REFERENCES magpie.documents(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.document_versions
    ADD CONSTRAINT document_versions_document_id_fkey FOREIGN KEY (document_id) REFERENCES magpie.documents(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.group_members
    ADD CONSTRAINT group_members_group_id_fkey FOREIGN KEY (group_id) REFERENCES magpie.groups(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.group_members
    ADD CONSTRAINT group_members_user_id_fkey FOREIGN KEY (user_id) REFERENCES magpie.users(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_assignees
    ADD CONSTRAINT issue_assignees_issue_fkey FOREIGN KEY (issue) REFERENCES magpie.issues(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_comments
    ADD CONSTRAINT issue_comments_issue_fkey FOREIGN KEY (issue) REFERENCES magpie.issues(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_comments
    ADD CONSTRAINT issue_comments_parent_fkey FOREIGN KEY (parent) REFERENCES magpie.issue_comments(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_counters
    ADD CONSTRAINT issue_counters_space_id_fkey FOREIGN KEY (space_id) REFERENCES magpie.spaces(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_cycles
    ADD CONSTRAINT issue_cycles_space_id_fkey FOREIGN KEY (space_id) REFERENCES magpie.spaces(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_label_links
    ADD CONSTRAINT issue_label_links_issue_fkey FOREIGN KEY (issue) REFERENCES magpie.issues(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_label_links
    ADD CONSTRAINT issue_label_links_label_fkey FOREIGN KEY (label) REFERENCES magpie.issue_labels(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_labels
    ADD CONSTRAINT issue_labels_space_id_fkey FOREIGN KEY (space_id) REFERENCES magpie.spaces(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_relations
    ADD CONSTRAINT issue_relations_issue_fkey FOREIGN KEY (issue) REFERENCES magpie.issues(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_relations
    ADD CONSTRAINT issue_relations_other_fkey FOREIGN KEY (other) REFERENCES magpie.issues(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_subscribers
    ADD CONSTRAINT issue_subscribers_issue_fkey FOREIGN KEY (issue) REFERENCES magpie.issues(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issue_views
    ADD CONSTRAINT issue_views_space_id_fkey FOREIGN KEY (space_id) REFERENCES magpie.spaces(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.issues
    ADD CONSTRAINT issues_cycle_fkey FOREIGN KEY (cycle) REFERENCES magpie.issue_cycles(id) ON DELETE SET NULL;

ALTER TABLE ONLY magpie.issues
    ADD CONSTRAINT issues_parent_fkey FOREIGN KEY (parent) REFERENCES magpie.issues(id) ON DELETE SET NULL;

ALTER TABLE ONLY magpie.issues
    ADD CONSTRAINT issues_space_id_fkey FOREIGN KEY (space_id) REFERENCES magpie.spaces(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.job_log
    ADD CONSTRAINT job_log_job_id_fkey FOREIGN KEY (job_id) REFERENCES magpie.jobs(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.message_reactions
    ADD CONSTRAINT message_reactions_message_fkey FOREIGN KEY (message) REFERENCES magpie.messages(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.message_reads
    ADD CONSTRAINT message_reads_conversation_fkey FOREIGN KEY (conversation) REFERENCES magpie.conversations(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.messages
    ADD CONSTRAINT messages_conversation_fkey FOREIGN KEY (conversation) REFERENCES magpie.conversations(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.messages
    ADD CONSTRAINT messages_thread_fkey FOREIGN KEY (thread) REFERENCES magpie.messages(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.notification_prefs
    ADD CONSTRAINT notification_prefs_recipient_fkey FOREIGN KEY (recipient) REFERENCES magpie.users(principal) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.notifications
    ADD CONSTRAINT notifications_recipient_fkey FOREIGN KEY (recipient) REFERENCES magpie.users(principal) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.source_events
    ADD CONSTRAINT source_events_change_fkey FOREIGN KEY (change) REFERENCES magpie.change_requests(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.source_events
    ADD CONSTRAINT source_events_repository_fkey FOREIGN KEY (repository) REFERENCES magpie.repositories(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.source_invocations
    ADD CONSTRAINT source_invocations_change_fkey FOREIGN KEY (change) REFERENCES magpie.change_requests(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.source_invocations
    ADD CONSTRAINT source_invocations_repository_fkey FOREIGN KEY (repository) REFERENCES magpie.repositories(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.source_statuses
    ADD CONSTRAINT source_statuses_change_fkey FOREIGN KEY (change) REFERENCES magpie.change_requests(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.source_statuses
    ADD CONSTRAINT source_statuses_repository_fkey FOREIGN KEY (repository) REFERENCES magpie.repositories(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.space_sources
    ADD CONSTRAINT space_sources_repository_id_fkey FOREIGN KEY (repository_id) REFERENCES magpie.repositories(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.space_sources
    ADD CONSTRAINT space_sources_space_id_fkey FOREIGN KEY (space_id) REFERENCES magpie.spaces(id) ON DELETE CASCADE;

ALTER TABLE ONLY magpie.spaces
    ADD CONSTRAINT spaces_parent_fkey FOREIGN KEY (parent) REFERENCES magpie.spaces(id) ON DELETE RESTRICT;

ALTER TABLE ONLY magpie.users
    ADD CONSTRAINT users_avatar_fkey FOREIGN KEY (avatar) REFERENCES magpie.blobs(id) ON DELETE SET NULL;

INSERT INTO magpie.change_counter DEFAULT VALUES;

INSERT INTO magpie.groups (id, name, description, builtin)
VALUES (gen_random_uuid(), 'admins', 'People who manage the installation.', true);

INSERT INTO magpie.space_kinds (app, kind, label, description) VALUES
    ('magpie', 'team', 'Team', 'People who work together, and the projects they share.'),
    ('magpie', 'project', 'Project', 'A piece of work with its own members, settings and data.');

-- Messages: channels of spaces, and direct and group conversations, with
-- threads, reactions, read state and a log of changes for watches.
-- Access is Access's: a channel's resource conversation://<id> has its
-- space as parent; a direct or group conversation grants its members.

CREATE TABLE magpie.conversations (
    id          uuid PRIMARY KEY,
    kind        text NOT NULL CHECK (kind IN ('channel', 'direct', 'group')),
    space_id    uuid,
    name        text NOT NULL DEFAULT '',
    topic       text NOT NULL DEFAULT '',
    -- A direct conversation's two members, sorted, so there is one per pair.
    pair        text UNIQUE,
    archived    boolean NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT now(),
    created_by  text NOT NULL,
    last_seq    bigint NOT NULL DEFAULT 0,
    last_at     timestamptz,
    -- The latest change in it, from magpie.message_change_seq.
    version     bigint NOT NULL DEFAULT 0,
    CHECK ((kind = 'channel') = (space_id IS NOT NULL))
);

CREATE UNIQUE INDEX conversations_channel_name ON magpie.conversations (space_id, lower(name)) WHERE kind = 'channel';

CREATE TABLE magpie.conversation_members (
    conversation uuid NOT NULL REFERENCES magpie.conversations (id) ON DELETE CASCADE,
    principal    text NOT NULL,
    joined_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (conversation, principal)
);

CREATE INDEX conversation_members_principal ON magpie.conversation_members (principal);

CREATE TABLE magpie.messages (
    id           uuid PRIMARY KEY,
    conversation uuid NOT NULL REFERENCES magpie.conversations (id) ON DELETE CASCADE,
    seq          bigint NOT NULL,
    thread       uuid REFERENCES magpie.messages (id) ON DELETE CASCADE,
    author       text NOT NULL,
    body         text NOT NULL,
    -- Each {blob, name, contentType, size}, as it was when attached.
    attachments  jsonb NOT NULL DEFAULT '[]',
    mentions     text[] NOT NULL DEFAULT '{}',
    replies      integer NOT NULL DEFAULT 0,
    last_reply_at timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    edited_at    timestamptz,
    deleted      boolean NOT NULL DEFAULT false,
    version      bigint NOT NULL,
    UNIQUE (conversation, seq)
);

CREATE INDEX messages_thread ON magpie.messages (thread, seq) WHERE thread IS NOT NULL;
CREATE INDEX messages_created ON magpie.messages (created_at);
-- Whose messages a blob is attached to, for who may read it.
CREATE INDEX messages_attachments ON magpie.messages USING gin (attachments jsonb_path_ops);

CREATE TABLE magpie.message_reactions (
    message    uuid NOT NULL REFERENCES magpie.messages (id) ON DELETE CASCADE,
    emoji      text NOT NULL,
    principal  text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (message, emoji, principal)
);

CREATE TABLE magpie.message_reads (
    conversation uuid NOT NULL REFERENCES magpie.conversations (id) ON DELETE CASCADE,
    principal    text NOT NULL,
    read_seq     bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (conversation, principal)
);

-- Every change, in the order it committed within its conversation: each
-- is made holding the conversation's row lock. A watch follows it.
CREATE SEQUENCE magpie.message_change_seq;

CREATE TABLE magpie.message_changes (
    conversation uuid NOT NULL,
    seq          bigint NOT NULL,
    -- message: a message changed; removed: one was removed for good;
    -- conversation: the conversation changed; read: principal read on.
    kind         text NOT NULL CHECK (kind IN ('message', 'removed', 'conversation', 'read')),
    message      uuid,
    principal    text,
    at           timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (conversation, seq)
);

CREATE INDEX message_changes_at ON magpie.message_changes (at);

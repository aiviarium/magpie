-- Magpie's own sign-in (package signin): the accounts its issuer signs in,
-- their credentials and invites, the issuer's browser sessions, OAuth
-- state and signing keys. Secrets are kept only as SHA-256 hashes; keys
-- are sealed.
CREATE TABLE magpie.accounts (
    id uuid PRIMARY KEY REFERENCES magpie.users(id) ON DELETE CASCADE,
    login text UNIQUE,
    role text NOT NULL CHECK (role IN ('admin', 'member')),
    active boolean NOT NULL DEFAULT false,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    last_sign_in timestamp with time zone,
    failures integer NOT NULL DEFAULT 0,
    locked_until timestamp with time zone
);

CREATE TABLE magpie.passwords (
    account uuid PRIMARY KEY REFERENCES magpie.accounts(id) ON DELETE CASCADE,
    hash text NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    last_used timestamp with time zone
);

CREATE TABLE magpie.passkeys (
    id bytea PRIMARY KEY,
    account uuid NOT NULL REFERENCES magpie.accounts(id) ON DELETE CASCADE,
    name text NOT NULL,
    credential jsonb NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    last_used timestamp with time zone
);
CREATE INDEX passkeys_account ON magpie.passkeys (account);

CREATE TABLE magpie.invites (
    hash bytea PRIMARY KEY,
    account uuid NOT NULL REFERENCES magpie.accounts(id) ON DELETE CASCADE,
    kind text NOT NULL CHECK (kind IN ('invite', 'reset', 'credential')),
    created_by text NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    expires_at timestamp with time zone NOT NULL
);
CREATE INDEX invites_account ON magpie.invites (account);

CREATE TABLE magpie.signin_sessions (
    hash bytea PRIMARY KEY,
    account uuid NOT NULL REFERENCES magpie.accounts(id) ON DELETE CASCADE,
    created_at timestamp with time zone NOT NULL,
    seen_at timestamp with time zone NOT NULL,
    expires_at timestamp with time zone NOT NULL
);
CREATE INDEX signin_sessions_account ON magpie.signin_sessions (account);

CREATE TABLE magpie.auth_requests (
    id uuid PRIMARY KEY,
    request jsonb NOT NULL,
    account uuid REFERENCES magpie.accounts(id) ON DELETE CASCADE,
    auth_time timestamp with time zone,
    amr text[] NOT NULL DEFAULT '{}',
    code_hash bytea UNIQUE,
    expires_at timestamp with time zone NOT NULL
);

CREATE TABLE magpie.refresh_tokens (
    hash bytea PRIMARY KEY,
    family uuid NOT NULL,
    account uuid NOT NULL REFERENCES magpie.accounts(id) ON DELETE CASCADE,
    client_id text NOT NULL,
    scopes text[] NOT NULL,
    amr text[] NOT NULL DEFAULT '{}',
    auth_time timestamp with time zone NOT NULL,
    created_at timestamp with time zone NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    replaced_at timestamp with time zone
);
CREATE INDEX refresh_tokens_family ON magpie.refresh_tokens (family);
CREATE INDEX refresh_tokens_account ON magpie.refresh_tokens (account);

CREATE TABLE magpie.device_codes (
    hash bytea PRIMARY KEY,
    user_code text NOT NULL UNIQUE,
    client_id text NOT NULL,
    scopes text[] NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    polled_at timestamp with time zone,
    account uuid REFERENCES magpie.accounts(id) ON DELETE CASCADE,
    auth_time timestamp with time zone,
    denied boolean NOT NULL DEFAULT false
);

CREATE TABLE magpie.signing_keys (
    id text PRIMARY KEY,
    sealed bytea NOT NULL,
    created_at timestamp with time zone NOT NULL
);

-- The Nebula mesh (plan section 6): overlay addresses Rookery allocated,
-- the certificates it signed and revoked, and one-time invites. The CAs
-- are settings (their certificates) and sealed secrets (the online key).
-- Numbered 0010 so the platform's own migrations of phase 2b, written at
-- the same time, keep the numbers below it.

CREATE TABLE rookery.mesh_addresses (
    address    inet PRIMARY KEY,
    owner_kind text NOT NULL CHECK (owner_kind IN ('infra', 'host', 'machine', 'invite')),
    owner_id   text NOT NULL CHECK (owner_id <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (owner_kind, owner_id)
);

CREATE TABLE rookery.mesh_certificates (
    fingerprint text PRIMARY KEY,
    owner_kind  text NOT NULL CHECK (owner_kind IN ('infra', 'host', 'machine', 'invite')),
    owner_id    text NOT NULL,
    principal   text NOT NULL DEFAULT '',
    name        text NOT NULL DEFAULT '',
    address     inet NOT NULL,
    groups      text[] NOT NULL DEFAULT '{}',
    ca          text NOT NULL DEFAULT '',
    not_before  timestamptz NOT NULL,
    not_after   timestamptz NOT NULL,
    revoked_at  timestamptz,
    revoked_by  text NOT NULL DEFAULT '',
    reason      text NOT NULL DEFAULT ''
);
CREATE INDEX mesh_certificates_owner ON rookery.mesh_certificates (owner_kind, owner_id, not_before DESC);
CREATE INDEX mesh_certificates_principal ON rookery.mesh_certificates (principal) WHERE principal <> '';
CREATE INDEX mesh_certificates_revoked ON rookery.mesh_certificates (not_after) WHERE revoked_at IS NOT NULL;

CREATE TABLE rookery.mesh_invites (
    id          uuid PRIMARY KEY,
    token_hash  bytea NOT NULL UNIQUE,
    kind        text NOT NULL CHECK (kind IN ('person', 'host')),
    label       text NOT NULL DEFAULT '',
    host        uuid,
    created_at  timestamptz NOT NULL DEFAULT now(),
    created_by  text NOT NULL DEFAULT '',
    expires_at  timestamptz NOT NULL,
    uses        integer NOT NULL CHECK (uses >= 0),
    fingerprint text NOT NULL DEFAULT ''
);

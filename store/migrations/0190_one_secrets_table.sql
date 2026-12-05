-- One sealed secrets table serves rookery.secrets and Rookery's own
-- secrets, and the installation's settings live in rookery.storage under
-- namespace rookery. Nothing is carried over from the tables this drops.
DROP TABLE rookery.settings;
DROP TABLE rookery.secrets;
DROP TABLE rookery.ns_secrets;

-- A namespace's secrets: owner '' for the namespace's own, a principal for
-- a person's.
CREATE TABLE rookery.secrets (
    namespace   text NOT NULL CHECK (namespace <> ''),
    owner       text NOT NULL,
    name        text NOT NULL CHECK (name <> ''),
    sealed      bytea NOT NULL,
    updated_by  text NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (namespace, owner, name)
);

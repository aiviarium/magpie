-- One sealed secrets table serves magpie.secrets and Magpie's own
-- secrets, and the installation's settings live in magpie.storage under
-- namespace magpie. Nothing is carried over from the tables this drops.
DROP TABLE magpie.settings;
DROP TABLE magpie.secrets;
DROP TABLE magpie.ns_secrets;

-- A namespace's secrets: owner '' for the namespace's own, a principal for
-- a person's.
CREATE TABLE magpie.secrets (
    namespace   text NOT NULL CHECK (namespace <> ''),
    owner       text NOT NULL,
    name        text NOT NULL CHECK (name <> ''),
    sealed      bytea NOT NULL,
    updated_by  text NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (namespace, owner, name)
);

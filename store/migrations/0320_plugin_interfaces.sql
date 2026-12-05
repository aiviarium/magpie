-- Every canonical interface document an installed plugin has brought
-- across its versions. Kept until the plugin is uninstalled so hosts
-- still running an earlier service stay valid until apply updates them.
CREATE TABLE rookery.plugin_interfaces (
    plugin   text NOT NULL REFERENCES rookery.plugins(id) ON DELETE CASCADE,
    digest   bytea NOT NULL,
    document bytea NOT NULL,
    seq      bigserial NOT NULL,
    added_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (plugin, digest)
);

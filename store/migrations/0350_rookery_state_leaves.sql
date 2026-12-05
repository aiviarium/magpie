-- Rookery's own state (hosts, hub links and grants, the mesh, plugin records,
-- their interface history and web keys) lives in Rookery's SQLite state now.
-- Dropping a table drops its triggers and indexes with it. rookery.notify_changes
-- stays: the access tables' triggers still use it.
--
-- A folder source keeps its host_id, which loses the foreign key to the
-- hosts: the platform no longer knows the hosts.
DROP TABLE IF EXISTS rookery.plugin_interfaces;
DROP TABLE IF EXISTS rookery.plugins;
DROP TABLE IF EXISTS rookery.web_keys;
DROP TABLE IF EXISTS rookery.mesh_invites;
DROP TABLE IF EXISTS rookery.mesh_certificates;
DROP TABLE IF EXISTS rookery.mesh_addresses;
DROP TABLE IF EXISTS rookery.hub_grants;
DROP TABLE IF EXISTS rookery.hub_links;
DROP TABLE IF EXISTS rookery.hosts CASCADE;

-- The hosts, hub links and grants, the mesh, plugin records, their interface
-- history and web keys are no longer kept here.
-- Dropping a table drops its triggers and indexes with it. magpie.notify_changes
-- stays: the access tables' triggers still use it.
--
-- A folder source keeps its host_id, which loses the foreign key to the
-- hosts: the platform no longer knows the hosts.
DROP TABLE IF EXISTS magpie.plugin_interfaces;
DROP TABLE IF EXISTS magpie.plugins;
DROP TABLE IF EXISTS magpie.web_keys;
DROP TABLE IF EXISTS magpie.mesh_invites;
DROP TABLE IF EXISTS magpie.mesh_certificates;
DROP TABLE IF EXISTS magpie.mesh_addresses;
DROP TABLE IF EXISTS magpie.hub_grants;
DROP TABLE IF EXISTS magpie.hub_links;
DROP TABLE IF EXISTS magpie.hosts CASCADE;

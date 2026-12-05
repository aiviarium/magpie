-- Schedules, webhooks and connections had no user, so their tables are
-- gone. Dropping a table drops its indexes and triggers with it.
DROP TABLE IF EXISTS magpie.webhook_deliveries;
DROP TABLE IF EXISTS magpie.webhooks;
DROP TABLE IF EXISTS magpie.schedules;
DROP TABLE IF EXISTS magpie.connections;
DROP TABLE IF EXISTS magpie.connection_types;

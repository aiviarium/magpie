-- Schedules, webhooks and connections had no user, so their tables are
-- gone. Dropping a table drops its indexes and triggers with it.
DROP TABLE IF EXISTS rookery.webhook_deliveries;
DROP TABLE IF EXISTS rookery.webhooks;
DROP TABLE IF EXISTS rookery.schedules;
DROP TABLE IF EXISTS rookery.connections;
DROP TABLE IF EXISTS rookery.connection_types;

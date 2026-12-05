-- Interface documents travel in-band now: a host brings those its services
-- claim, so the server keeps no history of a plugin's documents.
DROP TABLE IF EXISTS rookery.plugin_interfaces;

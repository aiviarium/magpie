-- A person's picture: a blob they put. Everyone on the server may read the
-- blob while it is someone's picture. The blob going away takes the
-- picture with it.
ALTER TABLE magpie.users ADD COLUMN avatar uuid REFERENCES magpie.blobs (id) ON DELETE SET NULL;
CREATE INDEX users_avatar ON magpie.users (avatar) WHERE avatar IS NOT NULL;

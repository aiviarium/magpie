-- Settings set at more places, spaces in a tree, and people's handles.

-- A value's place is its scope and a subject naming which one: '' for
-- default and global, host:<hex>, space:<uuid hex>, user:<sub>, or
-- user:<sub>@space:<uuid hex> for a person's own value in one space
-- (member). A locked value stops every value after it in the chain.
ALTER TABLE rookery.setting_values ADD COLUMN subject text NOT NULL DEFAULT '';
ALTER TABLE rookery.setting_values ADD COLUMN locked boolean NOT NULL DEFAULT false;
UPDATE rookery.setting_values SET subject = CASE scope
    WHEN 'space' THEN 'space:' || replace(space_id::text, '-', '')
    WHEN 'user' THEN principal
    ELSE '' END;
DROP INDEX rookery.setting_values_key;
ALTER TABLE rookery.setting_values DROP COLUMN space_id;
ALTER TABLE rookery.setting_values DROP COLUMN principal;
ALTER TABLE rookery.setting_values DROP CONSTRAINT IF EXISTS setting_values_scope_check;
ALTER TABLE rookery.setting_values ADD CONSTRAINT setting_values_scope_check
    CHECK (scope IN ('default', 'global', 'host', 'space', 'user', 'member'));
ALTER TABLE rookery.setting_values ADD CONSTRAINT setting_values_subject_check
    CHECK ((scope IN ('default', 'global')) = (subject = ''));
ALTER TABLE rookery.setting_values ADD CONSTRAINT setting_values_lock_check
    CHECK (NOT locked OR scope IN ('default', 'global', 'host', 'space'));
CREATE UNIQUE INDEX setting_values_key ON rookery.setting_values (namespace, key, scope, subject);

-- A space may sit in another, such as a project in a team. Access
-- inherits along rookery.parents, which the platform keeps in step.
ALTER TABLE rookery.spaces ADD COLUMN parent uuid REFERENCES rookery.spaces (id) ON DELETE RESTRICT;
ALTER TABLE rookery.spaces ADD COLUMN description text NOT NULL DEFAULT '';
ALTER TABLE rookery.spaces ADD COLUMN archived boolean NOT NULL DEFAULT false;
ALTER TABLE rookery.spaces ADD CONSTRAINT spaces_parent_not_self CHECK (parent IS DISTINCT FROM id);
CREATE INDEX spaces_parent ON rookery.spaces (parent) WHERE parent IS NOT NULL;

-- Rookery's own kinds of space.
INSERT INTO rookery.space_kinds (plugin, kind, label, description) VALUES
    ('rookery', 'team', 'Team', 'People who work together, and the projects they share.'),
    ('rookery', 'project', 'Project', 'A piece of work with its own members, settings and data.')
ON CONFLICT DO NOTHING;

-- What a person is called in mentions, unique and lowercase, and how
-- they would like to be referred to.
ALTER TABLE rookery.users ADD COLUMN handle text;
ALTER TABLE rookery.users ADD COLUMN pronouns text NOT NULL DEFAULT '';
CREATE UNIQUE INDEX users_handle ON rookery.users (handle) WHERE handle IS NOT NULL;

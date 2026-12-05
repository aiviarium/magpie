-- Speed up reading recent message changes in order, and signal access
-- changes so live conversation lists drop channels a caller lost access
-- to without polling.

CREATE INDEX message_changes_seq ON magpie.message_changes (seq);

CREATE FUNCTION magpie.signal_access() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('magpie_signals', 'access');
    RETURN NULL;
END $$;

CREATE TRIGGER grants_signal AFTER INSERT OR UPDATE OR DELETE ON magpie.grants
    FOR EACH STATEMENT EXECUTE FUNCTION magpie.signal_access();
CREATE TRIGGER owners_signal AFTER INSERT OR UPDATE OR DELETE ON magpie.owners
    FOR EACH STATEMENT EXECUTE FUNCTION magpie.signal_access();
CREATE TRIGGER parents_signal AFTER INSERT OR UPDATE OR DELETE ON magpie.parents
    FOR EACH STATEMENT EXECUTE FUNCTION magpie.signal_access();
CREATE TRIGGER group_members_signal AFTER INSERT OR UPDATE OR DELETE ON magpie.group_members
    FOR EACH STATEMENT EXECUTE FUNCTION magpie.signal_access();

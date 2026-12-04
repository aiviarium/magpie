-- Speed up reading recent message changes in order, and signal access
-- changes so live conversation lists drop channels a caller lost access
-- to without polling.

CREATE INDEX message_changes_seq ON rookery.message_changes (seq);

CREATE FUNCTION rookery.signal_access() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('rookery_signals', 'access');
    RETURN NULL;
END $$;

CREATE TRIGGER grants_signal AFTER INSERT OR UPDATE OR DELETE ON rookery.grants
    FOR EACH STATEMENT EXECUTE FUNCTION rookery.signal_access();
CREATE TRIGGER owners_signal AFTER INSERT OR UPDATE OR DELETE ON rookery.owners
    FOR EACH STATEMENT EXECUTE FUNCTION rookery.signal_access();
CREATE TRIGGER parents_signal AFTER INSERT OR UPDATE OR DELETE ON rookery.parents
    FOR EACH STATEMENT EXECUTE FUNCTION rookery.signal_access();
CREATE TRIGGER group_members_signal AFTER INSERT OR UPDATE OR DELETE ON rookery.group_members
    FOR EACH STATEMENT EXECUTE FUNCTION rookery.signal_access();

-- Grants, owners and parents of resources go into the hub's document (a
-- host's grants become the policy of its node), so a change to them wakes
-- the leader's reconciler as a change to hosts does.
CREATE TRIGGER grants_changed AFTER INSERT OR UPDATE OR DELETE ON magpie.grants
    FOR EACH STATEMENT EXECUTE FUNCTION magpie.notify_changes();
CREATE TRIGGER owners_changed AFTER INSERT OR UPDATE OR DELETE ON magpie.owners
    FOR EACH STATEMENT EXECUTE FUNCTION magpie.notify_changes();
CREATE TRIGGER parents_changed AFTER INSERT OR UPDATE OR DELETE ON magpie.parents
    FOR EACH STATEMENT EXECUTE FUNCTION magpie.notify_changes();

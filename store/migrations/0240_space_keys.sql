-- A space's key, short and never changed, which references such as
-- ROOK-12 start with. Personal spaces have none. Spaces made before keys
-- get one from their slug.
ALTER TABLE rookery.spaces ADD COLUMN key text;
ALTER TABLE rookery.spaces ADD CONSTRAINT spaces_key_form CHECK (key ~ '^[A-Z][A-Z0-9]{1,9}$');
CREATE UNIQUE INDEX spaces_key ON rookery.spaces (key) WHERE key IS NOT NULL;
DO $$
DECLARE
    s record;
    base text;
    k text;
    n int;
BEGIN
    FOR s IN SELECT id, slug FROM rookery.spaces WHERE NOT personal AND key IS NULL ORDER BY created_at LOOP
        base := left(regexp_replace(upper(s.slug), '[^A-Z0-9]', '', 'g'), 4);
        IF base !~ '^[A-Z]' THEN base := left('S' || base, 4); END IF;
        IF length(base) < 2 THEN base := base || 'X'; END IF;
        k := base;
        n := 1;
        WHILE EXISTS (SELECT 1 FROM rookery.spaces WHERE key = k) LOOP
            n := n + 1;
            k := base || n;
        END LOOP;
        UPDATE rookery.spaces SET key = k WHERE id = s.id;
    END LOOP;
END $$;

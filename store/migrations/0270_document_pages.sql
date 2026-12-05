-- Documents as pages: a rank orders the documents under one parent by
-- hand, and every document is an entity, so search finds it and its
-- mentions are references (backlinks).

ALTER TABLE rookery.documents ADD COLUMN rank text COLLATE "C";

-- The documents there are keep their order, oldest first. A rank is base-62
-- digits that never end in 0 (platform/internal/rank): eight decimal digits
-- and a V.
UPDATE rookery.documents AS d SET rank = lpad(o.n::text, 8, '0') || 'V'
FROM (SELECT id, row_number() OVER (PARTITION BY parent ORDER BY created_at, id) AS n FROM rookery.documents) AS o
WHERE d.id = o.id;

ALTER TABLE rookery.documents ALTER COLUMN rank SET NOT NULL;

DROP INDEX rookery.documents_by_parent;
CREATE INDEX documents_by_parent ON rookery.documents (parent, rank);

-- The entities of the documents there are, as documents.Index registers
-- them. Their owners and parents in the grants are set already.
INSERT INTO rookery.entities (scheme, id, namespace, title, space_id, parent, owner, search_text, search, updated_at)
SELECT 'document', replace(d.id::text, '-', ''), 'rookery', t.title, d.space_id, d.parent, d.created_by, left(d.search_text, 65536),
    setweight(to_tsvector('simple', t.title), 'A') || setweight(to_tsvector('simple', left(d.search_text, 65536)), 'C'), d.updated_at
FROM rookery.documents AS d,
    LATERAL (SELECT CASE WHEN d.title <> '' THEN d.title WHEN d.content_title <> '' THEN d.content_title ELSE 'Untitled' END AS title) AS t
ON CONFLICT (scheme, id) DO NOTHING;

INSERT INTO rookery.refs (src, field, dst)
SELECT 'document://' || replace(d.id::text, '-', ''), '', m
FROM rookery.documents AS d, unnest(d.mentions) AS m
WHERE m LIKE '%://%'
ON CONFLICT DO NOTHING;

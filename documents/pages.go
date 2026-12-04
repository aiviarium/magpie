package documents

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/internal/rank"
)

// index registers a document in the entity index as it is now: its
// title, space, parent, plain text and the entities it mentions. The
// index is derived, and the next change registers it again, so a failure
// is logged, not returned.
func (d *Documents) index(ctx context.Context, id [16]byte) {
	if d.ents == nil {
		return
	}
	var text string
	var mentions []string
	doc, err := scanDoc(dbtx.On(ctx, d.pool).QueryRow(ctx, "SELECT "+docColumns+" FROM rookery.documents WHERE id = $1", id))
	if err == nil {
		err = dbtx.On(ctx, d.pool).QueryRow(ctx, "SELECT search_text, mentions FROM rookery.documents WHERE id = $1", id).Scan(&text, &mentions)
	}
	if err != nil {
		d.log.Warn("cannot read a document to index it", "document", URI(id), "err", err)
		return
	}
	refs := make([]string, 0, len(mentions))
	for _, m := range mentions {
		if _, _, err := entities.ParseURI(m); err == nil && m != doc.URI() && len(refs) < 1000 {
			refs = append(refs, m)
		}
	}
	if _, err := d.ents.Register(ctx, "", entities.Record{URI: doc.URI(), Title: doc.Title, Space: doc.Space, Parent: doc.Parent,
		Owner: doc.CreatedBy, SearchText: text, Refs: refs}); err != nil {
		d.log.Warn("cannot index a document", "document", doc.URI(), "err", err)
	}
}

// lockSiblings serialises the ranks of the documents under parent, so two
// moves to one place cannot take the same rank.
func lockSiblings(ctx context.Context, tx pgx.Tx, parent string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('rookery.documents.rank:' || $1, 0))", parent)
	return err
}

// lastRank is the last rank under parent, leaving out document not, after
// locking the parent's ranks.
func lastRank(ctx context.Context, tx pgx.Tx, parent string, not [16]byte) (string, error) {
	if err := lockSiblings(ctx, tx, parent); err != nil {
		return "", err
	}
	var last *string
	err := tx.QueryRow(ctx, "SELECT max(rank) FROM rookery.documents WHERE parent = $1 AND id <> $2", parent, not).Scan(&last)
	if last == nil {
		return "", err
	}
	return *last, err
}

// IsPage reports whether an entity may hold pages: a space or a document.
// Only pages move between parents, since other documents belong to the
// thing they are attached to, such as an issue's description.
func IsPage(parent string) bool {
	if rest, ok := strings.CutPrefix(parent, "space://"); ok {
		_, ok := ids.Parse(rest)
		return ok
	}
	if rest, ok := strings.CutPrefix(parent, Scheme+"://"); ok {
		_, ok := ids.Parse(rest)
		return ok
	}
	return false
}

// PageSpace is the space of the pages under parent, a space or a
// document: the space itself, or the document's.
func (d *Documents) PageSpace(ctx context.Context, parent string) (*[16]byte, error) {
	if rest, ok := strings.CutPrefix(parent, "space://"); ok {
		if id, ok := ids.Parse(rest); ok {
			return &id, nil
		}
	}
	if rest, ok := strings.CutPrefix(parent, Scheme+"://"); ok {
		if id, ok := ids.Parse(rest); ok {
			doc, err := d.Get(ctx, id)
			if err != nil {
				return nil, err
			}
			return doc.Space, nil
		}
	}
	return nil, fmt.Errorf("%q is neither a space nor a document: %w", parent, api.ErrInvalid)
}

// Move is where to move a document.
type Move struct {
	// Parent is the space or document to move a page to; "" keeps its
	// parent.
	Parent string
	// After and Before are documents of the same parent to put it
	// between. Neither keeps its place, or puts it last under a new
	// parent.
	After, Before *[16]byte
}

// maxDepth bounds the walk up a page's parents.
const maxDepth = 1000

// Move moves a document among the documents of its parent, or a page to
// another parent. Under a new parent it takes that parent's grants, and
// it and the pages under it take that parent's space. The caller checked
// who may.
func (d *Documents) Move(ctx context.Context, id [16]byte, m Move, by string) (Document, error) {
	var doc Document
	var moved [][16]byte // the documents whose space or parent changed, to index again
	err := dbtx.Begin(ctx, d.pool, func(ctx context.Context, tx pgx.Tx) error {
		old, err := scanDoc(tx.QueryRow(ctx, "SELECT "+docColumns+" FROM rookery.documents WHERE id = $1 FOR UPDATE", id))
		if err != nil {
			return err
		}
		parent, space := old.Parent, old.Space
		reparent := m.Parent != "" && m.Parent != old.Parent
		if reparent {
			if !IsPage(old.Parent) || !IsPage(m.Parent) {
				return fmt.Errorf("only a page moves to another parent: a document attached to a space or a document, to a space or a document: %w", api.ErrInvalid)
			}
			if m.Parent == old.URI() {
				return fmt.Errorf("a page is not its own parent: %w", api.ErrInvalid)
			}
			if space, err = d.PageSpace(ctx, m.Parent); err != nil {
				return err
			}
			if err := d.checkLoop(ctx, tx, id, m.Parent); err != nil {
				return err
			}
			parent = m.Parent
		}
		r := old.Rank
		if err := lockSiblings(ctx, tx, parent); err != nil {
			return err
		}
		switch {
		case m.After != nil || m.Before != nil:
			if r, err = d.between(ctx, tx, id, parent, m.After, m.Before); err != nil {
				return err
			}
		case reparent:
			if r, err = lastRank(ctx, tx, parent, id); err != nil {
				return err
			}
			r = rank.Between(r, "")
		}
		var sp any
		if space != nil {
			sp = *space
		}
		if doc, err = scanDoc(tx.QueryRow(ctx, `UPDATE rookery.documents SET parent = $2, space_id = $3, rank = $4, updated_at = now(), updated_by = $5
			WHERE id = $1 RETURNING `+docColumns, id, parent, sp, r, by)); err != nil {
			return err
		}
		if !reparent {
			return nil
		}
		moved = append(moved, id)
		if err := d.fac.Access().SetParent(ctx, doc.URI(), parent); err != nil {
			return err
		}
		if sameSpace(old.Space, space) {
			return nil
		}
		// The pages under it go with it to the other space.
		rows, err := tx.Query(ctx, `WITH RECURSIVE down(id, depth) AS (
				SELECT c.id, 1 FROM rookery.documents c WHERE c.parent = $1
				UNION ALL
				SELECT c.id, down.depth + 1 FROM rookery.documents c JOIN down ON c.parent = 'document://' || replace(down.id::text, '-', '')
				WHERE down.depth < $3)
			UPDATE rookery.documents SET space_id = $2 WHERE id IN (SELECT id FROM down) RETURNING id`, doc.URI(), sp, maxDepth)
		if err != nil {
			return err
		}
		under, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
		moved = append(moved, under...)
		return err
	})
	if err != nil {
		return Document{}, err
	}
	for _, m := range moved {
		d.index(ctx, m)
	}
	return doc, nil
}

func sameSpace(a, b *[16]byte) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// checkLoop refuses to put a page under itself or a page under it.
func (d *Documents) checkLoop(ctx context.Context, tx pgx.Tx, id [16]byte, parent string) error {
	rest, ok := strings.CutPrefix(parent, Scheme+"://")
	if !ok {
		return nil
	}
	start, ok := ids.Parse(rest)
	if !ok {
		return fmt.Errorf("%q is not a document's URI: %w", parent, api.ErrInvalid)
	}
	var loop bool
	err := tx.QueryRow(ctx, `WITH RECURSIVE up(id, parent, depth) AS (
			SELECT id, parent, 0 FROM rookery.documents WHERE id = $1
			UNION ALL
			SELECT d.id, d.parent, up.depth + 1 FROM rookery.documents d
			JOIN up ON d.id = (CASE WHEN up.parent ~ '^document://[0-9a-f]{32}$' THEN substr(up.parent, 12)::uuid END)
			WHERE up.depth < $3)
		SELECT EXISTS (SELECT 1 FROM up WHERE id = $2)`, start, id, maxDepth).Scan(&loop)
	if err != nil {
		return err
	}
	if loop {
		return fmt.Errorf("a page cannot move under itself or a page under it: %w", api.ErrInvalid)
	}
	return nil
}

// between is a rank for document id under parent: after one document,
// before another, or between two, all of that parent.
func (d *Documents) between(ctx context.Context, tx pgx.Tx, id [16]byte, parent string, after, before *[16]byte) (string, error) {
	rankOf := func(other [16]byte) (string, error) {
		if other == id {
			return "", fmt.Errorf("a document is not placed next to itself: %w", api.ErrInvalid)
		}
		var r string
		err := tx.QueryRow(ctx, "SELECT rank FROM rookery.documents WHERE id = $1 AND parent = $2", other, parent).Scan(&r)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("document %s is not attached to %s: %w", ids.Hex(other), parent, api.ErrInvalid)
		}
		return r, err
	}
	var lo, hi *string
	if after != nil {
		r, err := rankOf(*after)
		if err != nil {
			return "", err
		}
		lo = &r
	}
	if before != nil {
		r, err := rankOf(*before)
		if err != nil {
			return "", err
		}
		hi = &r
	}
	switch {
	case lo != nil && hi != nil:
		if *lo >= *hi {
			return "", fmt.Errorf("the document to come after is not before the one to come before: %w", api.ErrInvalid)
		}
	case lo != nil:
		if err := tx.QueryRow(ctx, "SELECT min(rank) FROM rookery.documents WHERE parent = $1 AND rank > $2 AND id <> $3", parent, *lo, id).Scan(&hi); err != nil {
			return "", err
		}
	default:
		if err := tx.QueryRow(ctx, "SELECT max(rank) FROM rookery.documents WHERE parent = $1 AND rank < $2 AND id <> $3", parent, *hi, id).Scan(&lo); err != nil {
			return "", err
		}
	}
	return rank.Between(deref(lo), deref(hi)), nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// EntityText is a document's title and whole plain text, for the entity
// index's Text; ok is false for a URI that is not a document's.
func (d *Documents) EntityText(ctx context.Context, uri string) (string, bool, error) {
	rest, ok := strings.CutPrefix(uri, Scheme+"://")
	if !ok {
		return "", false, nil
	}
	id, ok := ids.Parse(rest)
	if !ok {
		return "", false, nil
	}
	doc, err := d.Get(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	ix, err := d.Indexed(ctx, id)
	if err != nil {
		return "", false, err
	}
	if ix.Text == "" {
		return doc.Title, true, nil
	}
	return doc.Title + "\n\n" + ix.Text, true, nil
}

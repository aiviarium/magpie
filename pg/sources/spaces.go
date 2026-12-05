package sources

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/aiviarium/magpie/sources"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/pg/dbtx"
)

const sourceColumns = "id, space_id, kind, coalesce(label, ''), repository_id, coalesce(facet, ''), coalesce(path, ''), coalesce(uri, ''), position, created_at, created_by"

func scanSource(row pgx.Row) (sources.Source, error) {
	var x sources.Source
	err := row.Scan(&x.ID, &x.Space, &x.Kind, &x.Label, &x.Repository, &x.Facet, &x.Path, &x.URI, &x.Position, &x.CreatedAt, &x.CreatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, fmt.Errorf("no such source: %w", api.ErrNotFound)
	}
	return x, err
}

// AddSource adds a source at the end of its space's list.
func (s *Sources) AddSource(ctx context.Context, n sources.NewSource) (sources.Source, error) {
	n, err := n.Check()
	if err != nil {
		return sources.Source{}, err
	}
	id := ids.New()
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		// The space's row orders adds, so two never take one position.
		var one int
		err := tx.QueryRow(ctx, "SELECT 1 FROM magpie.spaces WHERE id = $1 FOR UPDATE", n.Space).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no such space: %w", api.ErrNotFound)
		}
		if err != nil {
			return err
		}
		var count, next int
		if err := tx.QueryRow(ctx, "SELECT count(*), coalesce(max(position) + 1, 0) FROM magpie.space_sources WHERE space_id = $1",
			n.Space).Scan(&count, &next); err != nil {
			return err
		}
		if count >= sources.MaxSources {
			return fmt.Errorf("a space holds at most %d sources: %w", sources.MaxSources, api.ErrInvalid)
		}
		_, err = tx.Exec(ctx, `INSERT INTO magpie.space_sources (id, space_id, kind, label, repository_id, facet, path, uri, position, created_by)
			VALUES ($1, $2, $3, nullif($4, ''), $5, nullif($6, ''), nullif($7, ''), nullif($8, ''), $9, $10)`,
			id, n.Space, n.Kind, n.Label, n.Repository, n.Facet, n.Path, n.URI, next, n.By)
		var pe *pgconn.PgError
		switch {
		case isUnique(err):
			return fmt.Errorf("the space holds this %s already: %w", n.Kind, api.ErrExists)
		case errors.As(err, &pe) && pe.Code == "23503":
			return fmt.Errorf("the %s is gone: %w", n.Kind, api.ErrNotFound)
		}
		return err
	})
	if err != nil {
		return sources.Source{}, err
	}
	return s.SpaceSource(ctx, id)
}

// SpaceSource is one source.
func (s *Sources) SpaceSource(ctx context.Context, id [16]byte) (sources.Source, error) {
	return scanSource(s.q(ctx).QueryRow(ctx, "SELECT "+sourceColumns+" FROM magpie.space_sources WHERE id = $1", id))
}

// SpaceSources are a space's sources, in its order.
func (s *Sources) SpaceSources(ctx context.Context, space [16]byte) ([]sources.Source, error) {
	rows, err := s.q(ctx).Query(ctx, "SELECT "+sourceColumns+` FROM magpie.space_sources WHERE space_id = $1
		ORDER BY position, created_at, id`, space)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (sources.Source, error) { return scanSource(r) })
}

// UpdateSource relabels a source, "" taking its label away, or moves it
// to a place in its space's list, from 0; nil leaves either.
func (s *Sources) UpdateSource(ctx context.Context, id [16]byte, label *string, position *int) (sources.Source, error) {
	if label != nil {
		l, err := sources.Line("label", *label, sources.MaxName, false)
		if err != nil {
			return sources.Source{}, err
		}
		label = &l
	}
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		x, err := scanSource(tx.QueryRow(ctx, "SELECT "+sourceColumns+" FROM magpie.space_sources WHERE id = $1", id))
		if err != nil {
			return err
		}
		if label != nil {
			if _, err := tx.Exec(ctx, "UPDATE magpie.space_sources SET label = nullif($2, '') WHERE id = $1", id, *label); err != nil {
				return err
			}
		}
		if position == nil {
			return nil
		}
		rows, err := tx.Query(ctx, `SELECT id FROM magpie.space_sources WHERE space_id = $1 ORDER BY position, created_at, id FOR UPDATE`, x.Space)
		if err != nil {
			return err
		}
		order, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
		if err != nil {
			return err
		}
		order = slices.DeleteFunc(order, func(o [16]byte) bool { return o == id })
		at := min(max(*position, 0), len(order))
		order = slices.Insert(order, at, id)
		// Numbering the list again keeps positions the places people see.
		for i, o := range order {
			if _, err := tx.Exec(ctx, "UPDATE magpie.space_sources SET position = $2 WHERE id = $1", o, i); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return sources.Source{}, err
	}
	return s.SpaceSource(ctx, id)
}

// RemoveSource takes a source out of its space; one that is gone is
// fine.
func (s *Sources) RemoveSource(ctx context.Context, id [16]byte) error {
	_, err := s.q(ctx).Exec(ctx, "DELETE FROM magpie.space_sources WHERE id = $1", id)
	return err
}

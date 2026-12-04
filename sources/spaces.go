package sources

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// What a space's source is.
const (
	KindRepository = "repository"
	KindFolder     = "folder"
	KindDocument   = "document"
)

// Limits of a space's sources.
const (
	MaxSources = 200
	MaxPath    = 4096
)

// Source is something a space works from: a repository, a folder on a
// host, or a document, which is any entity.
type Source struct {
	ID    [16]byte
	Space [16]byte
	Kind  string
	// Label is what a member named it for the space, or "".
	Label      string
	Repository *[16]byte
	Host       *[16]byte
	Path       string
	URI        string
	Position   int
	CreatedAt  time.Time
	CreatedBy  string
}

// NewSource is a source to add. The caller has checked the actor may use
// the space and reach the source.
type NewSource struct {
	Space      [16]byte
	Kind       string
	Label      string
	Repository *[16]byte
	Host       *[16]byte
	Path       string
	URI        string
	By         string
}

func (n NewSource) check() (NewSource, error) {
	label, err := line("label", n.Label, MaxName, false)
	if err != nil {
		return n, err
	}
	n.Label = label
	switch n.Kind {
	case KindRepository:
		if n.Repository == nil || n.Host != nil || n.Path != "" || n.URI != "" {
			return n, fmt.Errorf("a repository source names a repository, and only that: %w", api.ErrInvalid)
		}
	case KindFolder:
		if n.Host == nil || n.Repository != nil || n.URI != "" {
			return n, fmt.Errorf("a folder source names a host and a path, and only those: %w", api.ErrInvalid)
		}
		if !strings.HasPrefix(n.Path, "/") || path.Clean(n.Path) != n.Path || strings.ContainsRune(n.Path, 0) || len(n.Path) > MaxPath {
			return n, fmt.Errorf("a folder's path is absolute and clean, such as /srv/assets: %w", api.ErrInvalid)
		}
	case KindDocument:
		if n.Repository != nil || n.Host != nil || n.Path != "" {
			return n, fmt.Errorf("a document source names an entity's URI, and only that: %w", api.ErrInvalid)
		}
		if _, _, err := entities.ParseURI(n.URI); err != nil {
			return n, err
		}
	default:
		return n, fmt.Errorf("a source is a repository, a folder or a document, not %q: %w", n.Kind, api.ErrInvalid)
	}
	return n, nil
}

const sourceColumns = "id, space_id, kind, coalesce(label, ''), repository_id, host_id, coalesce(path, ''), coalesce(uri, ''), position, created_at, created_by"

func scanSource(row pgx.Row) (Source, error) {
	var x Source
	err := row.Scan(&x.ID, &x.Space, &x.Kind, &x.Label, &x.Repository, &x.Host, &x.Path, &x.URI, &x.Position, &x.CreatedAt, &x.CreatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, fmt.Errorf("no such source: %w", api.ErrNotFound)
	}
	return x, err
}

// AddSource adds a source at the end of its space's list.
func (s *Sources) AddSource(ctx context.Context, n NewSource) (Source, error) {
	n, err := n.check()
	if err != nil {
		return Source{}, err
	}
	id := ids.New()
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		// The space's row orders adds, so two never take one position.
		var one int
		err := tx.QueryRow(ctx, "SELECT 1 FROM rookery.spaces WHERE id = $1 FOR UPDATE", n.Space).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no such space: %w", api.ErrNotFound)
		}
		if err != nil {
			return err
		}
		var count, next int
		if err := tx.QueryRow(ctx, "SELECT count(*), coalesce(max(position) + 1, 0) FROM rookery.space_sources WHERE space_id = $1",
			n.Space).Scan(&count, &next); err != nil {
			return err
		}
		if count >= MaxSources {
			return fmt.Errorf("a space holds at most %d sources: %w", MaxSources, api.ErrInvalid)
		}
		_, err = tx.Exec(ctx, `INSERT INTO rookery.space_sources (id, space_id, kind, label, repository_id, host_id, path, uri, position, created_by)
			VALUES ($1, $2, $3, nullif($4, ''), $5, $6, nullif($7, ''), nullif($8, ''), $9, $10)`,
			id, n.Space, n.Kind, n.Label, n.Repository, n.Host, n.Path, n.URI, next, n.By)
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
		return Source{}, err
	}
	return s.SpaceSource(ctx, id)
}

// SpaceSource is one source.
func (s *Sources) SpaceSource(ctx context.Context, id [16]byte) (Source, error) {
	return scanSource(s.q(ctx).QueryRow(ctx, "SELECT "+sourceColumns+" FROM rookery.space_sources WHERE id = $1", id))
}

// SpaceSources are a space's sources, in its order.
func (s *Sources) SpaceSources(ctx context.Context, space [16]byte) ([]Source, error) {
	rows, err := s.q(ctx).Query(ctx, "SELECT "+sourceColumns+` FROM rookery.space_sources WHERE space_id = $1
		ORDER BY position, created_at, id`, space)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Source, error) { return scanSource(r) })
}

// UpdateSource relabels a source, "" taking its label away, or moves it
// to a place in its space's list, from 0; nil leaves either.
func (s *Sources) UpdateSource(ctx context.Context, id [16]byte, label *string, position *int) (Source, error) {
	if label != nil {
		l, err := line("label", *label, MaxName, false)
		if err != nil {
			return Source{}, err
		}
		label = &l
	}
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		x, err := scanSource(tx.QueryRow(ctx, "SELECT "+sourceColumns+" FROM rookery.space_sources WHERE id = $1", id))
		if err != nil {
			return err
		}
		if label != nil {
			if _, err := tx.Exec(ctx, "UPDATE rookery.space_sources SET label = nullif($2, '') WHERE id = $1", id, *label); err != nil {
				return err
			}
		}
		if position == nil {
			return nil
		}
		rows, err := tx.Query(ctx, `SELECT id FROM rookery.space_sources WHERE space_id = $1 ORDER BY position, created_at, id FOR UPDATE`, x.Space)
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
			if _, err := tx.Exec(ctx, "UPDATE rookery.space_sources SET position = $2 WHERE id = $1", o, i); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Source{}, err
	}
	return s.SpaceSource(ctx, id)
}

// RemoveSource takes a source out of its space; one that is gone is
// fine.
func (s *Sources) RemoveSource(ctx context.Context, id [16]byte) error {
	_, err := s.q(ctx).Exec(ctx, "DELETE FROM rookery.space_sources WHERE id = $1", id)
	return err
}

// Host is a host, as far as a provider list needs it.
type Host struct {
	ID   [16]byte
	Name string
}

// Hosts are the hosts Rookery keeps, by name.
func (s *Sources) Hosts(ctx context.Context) ([]Host, error) {
	rows, err := s.q(ctx).Query(ctx, "SELECT id, name FROM rookery.hosts ORDER BY name, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Host
	for rows.Next() {
		var h Host
		if err := rows.Scan(&h.ID, &h.Name); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// HostName is a host's name, for a folder's title.
func (s *Sources) HostName(ctx context.Context, id [16]byte) (string, error) {
	var name string
	err := s.q(ctx).QueryRow(ctx, "SELECT name FROM rookery.hosts WHERE id = $1", id).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("no such host: %w", api.ErrNotFound)
	}
	return name, err
}

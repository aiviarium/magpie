// Package sources keeps the sources on Postgres.
package sources

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aiviarium/magpie/sources"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/entities"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/pg/dbtx"
)

// spaceURI is a space's resource.
func spaceURI(id [16]byte) string { return "space://" + ids.Hex(id) }

// Options configure New.
type Options struct {
	Pool     *pgxpool.Pool
	Platform api.Facilities
	// Entities indexes repositories and change requests; nil leaves them
	// out of search.
	Entities *entities.Entities
	// Signals wakes watches; nil polls.
	Signals sources.Signals
	// Poll is how often a watch looks for changes without a signal
	// (default 2 s; 200 ms without Signals).
	Poll time.Duration
	Log  *slog.Logger
}

var _ sources.Storage = (*Sources)(nil)

// Sources is sources.Storage on Postgres.
type Sources struct {
	o   Options
	log *slog.Logger
}

// New makes the sources. It starts nothing.
func New(o Options) (*Sources, error) {
	if o.Pool == nil || o.Platform == nil {
		return nil, errors.New("sources: a pool and the facilities are required")
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Sources{o: o, log: log}, nil
}

func (s *Sources) q(ctx context.Context) dbtx.Querier { return dbtx.On(ctx, s.o.Pool) }

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// ---- repositories

const repoColumns = "id, name, space_id, provider, locator, description, created_at, created_by"

func scanRepo(row pgx.Row) (sources.Repository, error) {
	var r sources.Repository
	err := row.Scan(&r.ID, &r.Name, &r.Space, &r.Provider, &r.Locator, &r.Description, &r.CreatedAt, &r.CreatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, fmt.Errorf("no such repository: %w", api.ErrNotFound)
	}
	return r, err
}

// Register registers a repository. Without a space it is its registrar's:
// they own its resource.
func (s *Sources) Register(ctx context.Context, n sources.NewRepository) (sources.Repository, error) {
	name, err := sources.Line("name", n.Name, sources.MaxName, true)
	if err != nil {
		return sources.Repository{}, err
	}
	if !sources.FacetName.MatchString(n.Provider) || len(n.Provider) > 200 {
		return sources.Repository{}, fmt.Errorf("the provider %q is not a facet's name: %w", n.Provider, api.ErrInvalid)
	}
	locator, err := sources.Line("locator", n.Locator, sources.MaxLocator, true)
	if err != nil {
		return sources.Repository{}, err
	}
	desc, err := sources.Text("description", n.Description)
	if err != nil {
		return sources.Repository{}, err
	}
	if n.Space != nil {
		var one int
		err := s.q(ctx).QueryRow(ctx, "SELECT 1 FROM magpie.spaces WHERE id = $1", *n.Space).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return sources.Repository{}, fmt.Errorf("no such space: %w", api.ErrNotFound)
		}
		if err != nil {
			return sources.Repository{}, err
		}
	}
	id := ids.New()
	uri := sources.RepositoryURI(id)
	acc := s.o.Platform.Access()
	if n.Space != nil {
		err = acc.SetParent(ctx, uri, spaceURI(*n.Space))
	} else {
		err = acc.SetOwner(ctx, uri, n.By)
	}
	if err != nil {
		return sources.Repository{}, err
	}
	if _, err := s.q(ctx).Exec(ctx, `INSERT INTO magpie.repositories (id, name, space_id, provider, locator, description, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, name, n.Space, n.Provider, locator, desc, n.By); err != nil {
		_ = acc.Forget(context.WithoutCancel(ctx), uri)
		if isUnique(err) {
			return sources.Repository{}, fmt.Errorf("%s already holds a registered repository at %q: %w", n.Provider, locator, api.ErrExists)
		}
		return sources.Repository{}, err
	}
	r, err := s.Repository(ctx, id)
	if err != nil {
		return sources.Repository{}, err
	}
	s.indexRepo(ctx, r)
	if n.Space != nil {
		// A repository registered in a space is one of its sources. A space
		// already full of them keeps the repository, only not listed.
		if _, err := s.AddSource(ctx, sources.NewSource{Space: *n.Space, Kind: sources.KindRepository, Repository: &id, By: n.By}); err != nil &&
			!errors.Is(err, api.ErrExists) {
			s.log.Warn("a registered repository is not among its space's sources", "repository", ids.Hex(id), "err", err)
		}
	}
	return r, nil
}

// Repository is a registered repository.
func (s *Sources) Repository(ctx context.Context, id [16]byte) (sources.Repository, error) {
	return scanRepo(s.q(ctx).QueryRow(ctx, "SELECT "+repoColumns+" FROM magpie.repositories WHERE id = $1", id))
}

// Repositories are the registered repositories, by name: those of spaces,
// or with spaces empty all of them. The caller filters them by access.
func (s *Sources) Repositories(ctx context.Context, spaces [][16]byte) ([]sources.Repository, error) {
	if spaces == nil {
		spaces = [][16]byte{}
	}
	rows, err := s.q(ctx).Query(ctx, "SELECT "+repoColumns+` FROM magpie.repositories
		WHERE cardinality($1::uuid[]) = 0 OR space_id = ANY ($1) ORDER BY lower(name), id LIMIT $2`, spaces, sources.MaxRepoListing)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []sources.Repository{}
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateRepository changes a repository's name, description or locator.
func (s *Sources) UpdateRepository(ctx context.Context, id [16]byte, ch sources.RepoChange) (sources.Repository, error) {
	r, err := s.Repository(ctx, id)
	if err != nil {
		return r, err
	}
	if ch.Name != nil {
		if r.Name, err = sources.Line("name", *ch.Name, sources.MaxName, true); err != nil {
			return r, err
		}
	}
	if ch.Description != nil {
		if r.Description, err = sources.Text("description", *ch.Description); err != nil {
			return r, err
		}
	}
	if ch.Locator != nil {
		if r.Locator, err = sources.Line("locator", *ch.Locator, sources.MaxLocator, true); err != nil {
			return r, err
		}
	}
	if _, err := s.q(ctx).Exec(ctx, "UPDATE magpie.repositories SET name = $2, description = $3, locator = $4 WHERE id = $1",
		id, r.Name, r.Description, r.Locator); err != nil {
		if isUnique(err) {
			return r, fmt.Errorf("%s already holds a registered repository at %q: %w", r.Provider, r.Locator, api.ErrExists)
		}
		return r, err
	}
	s.indexRepo(ctx, r)
	return r, nil
}

// RemoveRepository forgets a repository with everything kept about it.
func (s *Sources) RemoveRepository(ctx context.Context, id [16]byte) error {
	rows, err := s.q(ctx).Query(ctx, "SELECT id FROM magpie.change_requests WHERE repository = $1", id)
	if err != nil {
		return err
	}
	changes, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
	if err != nil {
		return err
	}
	tag, err := s.q(ctx).Exec(ctx, "DELETE FROM magpie.repositories WHERE id = $1", id)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	for _, c := range changes {
		s.unindex(ctx, sources.ChangeURI(c))
	}
	s.unindex(ctx, sources.RepositoryURI(id))
	return s.o.Platform.Access().Forget(ctx, sources.RepositoryURI(id))
}

// ---- the index

func (s *Sources) indexRepo(ctx context.Context, r sources.Repository) {
	if s.o.Entities == nil {
		return
	}
	rec := entities.Record{URI: r.URI(), Title: r.Name, Subtitle: r.Description, Icon: "repository", Space: r.Space,
		SearchText: r.Description}
	if r.Space == nil {
		rec.Owner = r.CreatedBy
	}
	if _, err := s.o.Entities.Register(context.WithoutCancel(ctx), "", rec); err != nil {
		s.log.Warn("cannot index a repository", "repository", r.URI(), "err", err)
	}
}

func (s *Sources) unindex(ctx context.Context, uri string) {
	if s.o.Entities == nil {
		return
	}
	if _, err := s.o.Entities.Remove(ctx, "", uri); err != nil {
		s.log.Warn("cannot take an entity out of the index", "uri", uri, "err", err)
	}
}

// Package sources keeps what Rookery knows about code, whichever provider
// holds it (rookery.sources): repositories registered as a rookery.vcs@1
// facet and the provider's locator, and the general parts plugins build
// on: change requests, statuses, actions with their runs, and a timeline.
//
// Rookery never calls a provider here: callers read and change a
// repository at its provider's facet. A workflow, such as a merge queue,
// is a plugin that posts statuses, offers actions, answers their runs and
// adds events; nothing here knows of one.
//
// The caller (the facet) checks the actor's level on a repository's
// resource repository://<32 hex>, which sits in its space so the space's
// grants reach it; this package keeps the records, the timeline and the
// entities in step.
package sources

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// The URI schemes of repositories and change requests.
const (
	RepositoryScheme = "repository"
	ChangeScheme     = "change"
)

// RepositoryURI is a repository's resource and entity URI.
func RepositoryURI(id [16]byte) string { return RepositoryScheme + "://" + ids.Hex(id) }

// ChangeURI is a change request's entity URI.
func ChangeURI(id [16]byte) string { return ChangeScheme + "://" + ids.Hex(id) }

// SpaceURI is a space's resource.
func SpaceURI(id [16]byte) string { return "space://" + ids.Hex(id) }

// Limits.
const (
	MaxName        = 200
	MaxLocator     = 2048
	MaxTitle       = 1024
	MaxText        = 64 << 10
	MaxRef         = 1024
	MaxReviewers   = 50
	MaxLog         = 64 << 10
	MaxFields      = 30
	DefaultPage    = 50
	MaxPage        = 200
	DefaultEvents  = 100
	MaxEvents      = 500
	MaxRepoListing = 1000
)

// Signals tells of changes by key, as the store's listener hears them.
type Signals interface {
	Signal(ctx context.Context, key string) <-chan struct{}
}

// The store's signals of the timeline and of new runs of actions.
const (
	SignalEvents      = "sources"
	SignalInvocations = "sources.invocations"
)

// Options configure New.
type Options struct {
	Pool     *pgxpool.Pool
	Platform api.Facilities
	// Entities indexes repositories and change requests; nil leaves them
	// out of search.
	Entities *entities.Entities
	// Signals wakes watches; nil polls.
	Signals Signals
	// Hosts lists the machines a folder source can be on, by name; nil
	// gives none. The platform keeps no hosts: whoever runs it supplies them.
	Hosts func(ctx context.Context) ([]Host, error)
	// Poll is how often a watch looks for changes without a signal
	// (default 2 s; 200 ms without Signals).
	Poll time.Duration
	Log  *slog.Logger
}

// Sources are the records on Postgres.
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

// line checks one line of text: trimmed, UTF-8, not empty when required,
// at most limit characters.
func line(what, s string, limit int, required bool) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case !utf8.ValidString(s):
		return "", fmt.Errorf("the %s is not UTF-8: %w", what, api.ErrInvalid)
	case required && s == "":
		return "", fmt.Errorf("the %s is empty: %w", what, api.ErrInvalid)
	case utf8.RuneCountInString(s) > limit:
		return "", fmt.Errorf("the %s is longer than %d characters: %w", what, limit, api.ErrInvalid)
	case strings.ContainsAny(s, "\r\n"):
		return "", fmt.Errorf("the %s is one line: %w", what, api.ErrInvalid)
	}
	return s, nil
}

// text checks Markdown text.
func text(what, s string) (string, error) {
	if !utf8.ValidString(s) || len(s) > MaxText {
		return "", fmt.Errorf("the %s is UTF-8 of at most %d bytes: %w", what, MaxText, api.ErrInvalid)
	}
	return strings.TrimSpace(s), nil
}

// facetName is a Sparrow facet name: dot-separated parts of lowercase
// letters, digits, - and _.
var facetName = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z0-9][a-z0-9_-]*)*$`)

// ---- repositories

// Repository is a registered repository.
type Repository struct {
	ID          [16]byte
	Name        string
	Space       *[16]byte
	Provider    string
	Locator     string
	Description string
	CreatedAt   time.Time
	CreatedBy   string
}

// URI is the repository's URI.
func (r Repository) URI() string { return RepositoryURI(r.ID) }

const repoColumns = "id, name, space_id, provider, locator, description, created_at, created_by"

func scanRepo(row pgx.Row) (Repository, error) {
	var r Repository
	err := row.Scan(&r.ID, &r.Name, &r.Space, &r.Provider, &r.Locator, &r.Description, &r.CreatedAt, &r.CreatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, fmt.Errorf("no such repository: %w", api.ErrNotFound)
	}
	return r, err
}

// NewRepository is a repository to register.
type NewRepository struct {
	Name        string
	Space       *[16]byte
	Provider    string
	Locator     string
	Description string
	By          string
}

// Register registers a repository. Without a space it is its registrar's:
// they own its resource.
func (s *Sources) Register(ctx context.Context, n NewRepository) (Repository, error) {
	name, err := line("name", n.Name, MaxName, true)
	if err != nil {
		return Repository{}, err
	}
	if !facetName.MatchString(n.Provider) || len(n.Provider) > 200 {
		return Repository{}, fmt.Errorf("the provider %q is not a facet's name: %w", n.Provider, api.ErrInvalid)
	}
	locator, err := line("locator", n.Locator, MaxLocator, true)
	if err != nil {
		return Repository{}, err
	}
	desc, err := text("description", n.Description)
	if err != nil {
		return Repository{}, err
	}
	if n.Space != nil {
		var one int
		err := s.q(ctx).QueryRow(ctx, "SELECT 1 FROM rookery.spaces WHERE id = $1", *n.Space).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return Repository{}, fmt.Errorf("no such space: %w", api.ErrNotFound)
		}
		if err != nil {
			return Repository{}, err
		}
	}
	id := ids.New()
	uri := RepositoryURI(id)
	acc := s.o.Platform.Access()
	if n.Space != nil {
		err = acc.SetParent(ctx, uri, SpaceURI(*n.Space))
	} else {
		err = acc.SetOwner(ctx, uri, n.By)
	}
	if err != nil {
		return Repository{}, err
	}
	if _, err := s.q(ctx).Exec(ctx, `INSERT INTO rookery.repositories (id, name, space_id, provider, locator, description, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, name, n.Space, n.Provider, locator, desc, n.By); err != nil {
		_ = acc.Forget(context.WithoutCancel(ctx), uri)
		if isUnique(err) {
			return Repository{}, fmt.Errorf("%s already holds a registered repository at %q: %w", n.Provider, locator, api.ErrExists)
		}
		return Repository{}, err
	}
	r, err := s.Repository(ctx, id)
	if err != nil {
		return Repository{}, err
	}
	s.indexRepo(ctx, r)
	if n.Space != nil {
		// A repository registered in a space is one of its sources. A space
		// already full of them keeps the repository, only not listed.
		if _, err := s.AddSource(ctx, NewSource{Space: *n.Space, Kind: KindRepository, Repository: &id, By: n.By}); err != nil &&
			!errors.Is(err, api.ErrExists) {
			s.log.Warn("a registered repository is not among its space's sources", "repository", ids.Hex(id), "err", err)
		}
	}
	return r, nil
}

// Repository is a registered repository.
func (s *Sources) Repository(ctx context.Context, id [16]byte) (Repository, error) {
	return scanRepo(s.q(ctx).QueryRow(ctx, "SELECT "+repoColumns+" FROM rookery.repositories WHERE id = $1", id))
}

// Repositories are the registered repositories, by name: those of spaces,
// or with spaces empty all of them. The caller filters them by access.
func (s *Sources) Repositories(ctx context.Context, spaces [][16]byte) ([]Repository, error) {
	if spaces == nil {
		spaces = [][16]byte{}
	}
	rows, err := s.q(ctx).Query(ctx, "SELECT "+repoColumns+` FROM rookery.repositories
		WHERE cardinality($1::uuid[]) = 0 OR space_id = ANY ($1) ORDER BY lower(name), id LIMIT $2`, spaces, MaxRepoListing)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Repository{}
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RepoChange is what UpdateRepository changes; nil leaves a field.
type RepoChange struct {
	Name, Description, Locator *string
}

// UpdateRepository changes a repository's name, description or locator.
func (s *Sources) UpdateRepository(ctx context.Context, id [16]byte, ch RepoChange) (Repository, error) {
	r, err := s.Repository(ctx, id)
	if err != nil {
		return r, err
	}
	if ch.Name != nil {
		if r.Name, err = line("name", *ch.Name, MaxName, true); err != nil {
			return r, err
		}
	}
	if ch.Description != nil {
		if r.Description, err = text("description", *ch.Description); err != nil {
			return r, err
		}
	}
	if ch.Locator != nil {
		if r.Locator, err = line("locator", *ch.Locator, MaxLocator, true); err != nil {
			return r, err
		}
	}
	if _, err := s.q(ctx).Exec(ctx, "UPDATE rookery.repositories SET name = $2, description = $3, locator = $4 WHERE id = $1",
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
	rows, err := s.q(ctx).Query(ctx, "SELECT id FROM rookery.change_requests WHERE repository = $1", id)
	if err != nil {
		return err
	}
	changes, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
	if err != nil {
		return err
	}
	tag, err := s.q(ctx).Exec(ctx, "DELETE FROM rookery.repositories WHERE id = $1", id)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	for _, c := range changes {
		s.unindex(ctx, ChangeURI(c))
	}
	s.unindex(ctx, RepositoryURI(id))
	return s.o.Platform.Access().Forget(ctx, RepositoryURI(id))
}

// ---- the index

func (s *Sources) indexRepo(ctx context.Context, r Repository) {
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

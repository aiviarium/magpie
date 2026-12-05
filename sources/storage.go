// Package sources keeps what Magpie knows about code, whichever provider
// holds it (magpie.sources): repositories registered as a magpie.vcs@1
// facet and the provider's locator, and the general parts apps build
// on: change requests, statuses, actions with their runs, and a timeline.
//
// Magpie never calls a provider here: callers read and change a
// repository at its provider's facet. A workflow, such as a merge queue,
// is an app that posts statuses, offers actions, answers their runs and
// adds events; nothing here knows of one.
//
// The caller (the facet) checks the actor's level on a repository's
// resource repository://<32 hex>, which sits in its space so the space's
// grants reach it; this package keeps the records, the timeline and the
// entities in step.
package sources

import (
	"context"
	"log/slog"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/entities"
)

// Storage keeps the sources. pg/sources implements it on Postgres.
type Storage interface {
	Register(ctx context.Context, n NewRepository) (Repository, error)
	Repository(ctx context.Context, id [16]byte) (Repository, error)
	Repositories(ctx context.Context, spaces [][16]byte) ([]Repository, error)
	UpdateRepository(ctx context.Context, id [16]byte, ch RepoChange) (Repository, error)
	RemoveRepository(ctx context.Context, id [16]byte) error
	AddSource(ctx context.Context, n NewSource) (Source, error)
	SpaceSource(ctx context.Context, id [16]byte) (Source, error)
	SpaceSources(ctx context.Context, space [16]byte) ([]Source, error)
	UpdateSource(ctx context.Context, id [16]byte, label *string, position *int) (Source, error)
	RemoveSource(ctx context.Context, id [16]byte) error
	PostStatus(ctx context.Context, st Status) (Status, error)
	Statuses(ctx context.Context, t Target) ([]Status, error)
	DeclareAction(ctx context.Context, a Action) (Action, error)
	RemoveAction(ctx context.Context, namespace, id string) error
	Actions(ctx context.Context, t Target) ([]Action, error)
	Invoke(ctx context.Context, namespace, action string, t Target, in api.Values, by string) (Invocation, error)
	Invocation(ctx context.Context, id [16]byte) (Invocation, error)
	Invocations(ctx context.Context, namespace string, send func(Invocation) error) error
	Resolve(ctx context.Context, namespace string, id [16]byte, succeeded bool, message, by string) (Invocation, error)
	CheckTarget(ctx context.Context, t Target) (Target, error)
	AppendEvent(ctx context.Context, e Event) (Event, error)
	Events(ctx context.Context, q EventQuery) ([]Event, bool, error)
	WatchEvents(ctx context.Context, q EventQuery, check func(ctx context.Context) error, send func(Event) error) error
	Change(ctx context.Context, id [16]byte) (Change, error)
	CreateChange(ctx context.Context, n NewChange) (Change, bool, error)
	UpdateChange(ctx context.Context, id [16]byte, u Update, by, namespace string) (Change, error)
	Changes(ctx context.Context, q ChangeQuery) ([]Change, string, error)
	PostComment(ctx context.Context, n NewComment) (Comment, error)
	Review(ctx context.Context, change [16]byte, verdict, body, by string) (Change, error)
	Comments(ctx context.Context, change [16]byte) ([]Comment, error)
}

// Deps are what a Storage needs of the rest of Magpie.
type Deps struct {
	Platform api.Facilities
	// Entities indexes repositories and change requests; nil leaves them
	// out of search.
	Entities *entities.Entities
	// Signals wakes watches; nil polls.
	Signals Signals
	Log     *slog.Logger
}

// Package data is the data layer's contract: what apps declare, the
// values of their fields, the types of reads and writes, and Storage,
// which pg/data implements.
package data

import (
	"context"

	"github.com/aiviarium/magpie/api"
)

// Storage is the data layer as its callers use it: spaces, the
// collections apps declare, their rows, live queries and the change feed.
// Every read and write acts for an api.Actor and is checked there.
// pg/data is the one backend.
type Storage interface {
	// Install declares an app's collections and kinds of space; Uninstall
	// forgets them, and with purge drops their rows.
	Install(ctx context.Context, app string, decl Declarations) error
	Uninstall(ctx context.Context, app string, purge bool) error
	// Run keeps the change feed and live queries going until ctx ends.
	Run(ctx context.Context) error
	Declared(ctx context.Context, app string) ([]CollectionDef, error)
	Collections(ctx context.Context, app string) ([]Info, error)
	DropEmpty(ctx context.Context, app, name string) error
	Holds(ctx context.Context, app, name string) (bool, error)
	Alter(ctx context.Context, app string, s Step) error

	Live(ctx context.Context, a api.Actor, q Query, send func(LiveEvent) error) error
	Changes(ctx context.Context, a api.Actor, refs []Ref, after *uint64, send func(FeedEvent) error) error

	Insert(ctx context.Context, a api.Actor, in Insert, key string) (Row, error)
	Update(ctx context.Context, a api.Actor, u Update, key string) (Row, error)
	Upsert(ctx context.Context, a api.Actor, u Upsert, key string) (Row, error)
	Delete(ctx context.Context, a api.Actor, del Delete) (Row, error)
	Restore(ctx context.Context, a api.Actor, r Restore) (Row, error)
	Purge(ctx context.Context, a api.Actor, ref Ref, id [16]byte) (Row, error)
	Batch(ctx context.Context, a api.Actor, ops []Op, key string) ([]Result, error)
	Import(ctx context.Context, a api.Actor, im Import) (ImportResult, error)

	EnsurePersonal(ctx context.Context, principal string) (Space, error)
	Spaces(ctx context.Context, a api.Actor) ([]Space, error)
	Space(ctx context.Context, a api.Actor, ref SpaceRef) (Space, error)
	CreateSpace(ctx context.Context, a api.Actor, n NewSpace) (Space, error)
	UpdateSpace(ctx context.Context, a api.Actor, id [16]byte, ch SpaceChange) (Space, error)
	SpaceKinds(ctx context.Context) ([]SpaceKind, error)

	Find(ctx context.Context, a api.Actor, q Query) (Page, error)
	Get(ctx context.Context, a api.Actor, ref Ref, ids [][16]byte, trashed bool) ([]Row, error)
	Count(ctx context.Context, a api.Actor, q Query) (uint64, error)
	Aggregate(ctx context.Context, a api.Actor, q Aggregate) ([]Group, error)
	History(ctx context.Context, a api.Actor, ref Ref, id [16]byte, limit int, after string) ([]HistoryEntry, string, error)
}

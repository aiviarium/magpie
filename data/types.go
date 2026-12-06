package data

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aiviarium/magpie/api"
)

// Signals tells of changes by key, as the store's listener hears them
// (store.Store implements it).
type Signals interface {
	Signal(ctx context.Context, key string) <-chan struct{}
}

// Declarations are what an app keeps in the platform's data: its
// collections and the kinds of space it brings.
type Declarations struct {
	Collections []CollectionDef `json:"collections"`
	SpaceKinds  []SpaceKindDef  `json:"spaceKinds"`
}

// SpaceKindDef is a kind of space an app brings.
type SpaceKindDef struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// SchemaError lists the changes Install cannot make without steps (Alter).
type SchemaError struct {
	Differences []Difference
	Message     string
}

// FeedRetention is how long the change feed keeps changes.
const FeedRetention = 7 * 24 * time.Hour

// Difference is a change of a collection's definition that applying a
// definition cannot make by itself: it needs a step (Alter).
type Difference struct {
	Collection  string
	Field       string
	Description string
}

// LiveEvent is one event of a live query: exactly one field is set.
type LiveEvent struct {
	Page   *Page
	Change *RowChange
	// Reset: the result could not be kept current; a new page follows.
	Reset error
}

// RowChange is a change to a live query's result.
type RowChange struct {
	Op  string // added, changed, removed
	ID  [16]byte
	Row *Row // nil when removed
}

// MaxLiveChanges is how many changes a live query follows in one round;
// past that it resets.
const MaxLiveChanges = 1000

// FeedEvent is a change of a row on the change feed.
type FeedEvent struct {
	Seq        uint64
	Collection Ref
	Op         string
	ID         [16]byte
	Space      *[16]byte
	At         time.Time
	By         string
	Row        *Row // nil when it is gone
}

// FeedBatch is how many changes the feed reads at once.
const FeedBatch = 500

// Step is a change to an app's collection that a new definition cannot
// make by growing: renameField (From, To), dropField (Field),
// renameCollection (Collection is the old name, To the new), dropCollection
// and purgeTrash. It runs before Install applies the new definition.
type Step struct {
	Op, Collection, From, To, Field string
}

// Ref names a collection.
type Ref struct {
	Namespace string // the app
	Name      string
}

// Row is a row of a collection.
type Row struct {
	ID        [16]byte
	Rev       uint64 // 0 in a log
	Space     *[16]byte
	User      *[16]byte
	Seq       uint64 // in a log
	CreatedAt time.Time
	CreatedBy string
	UpdatedAt *time.Time
	UpdatedBy string
	DeletedAt *time.Time
	Values    api.Values
}

// Order is an ordering by one field.
type Order struct {
	Field      string
	Descending bool
}

// Query selects rows.
type Query struct {
	Collection Ref
	Spaces     [][16]byte
	// Where is the filter in its JSON shape (FILTER.md), nil for all.
	Where   any
	Search  string
	OrderBy []Order
	Select  []string
	Include []string
	Trashed bool
	Limit   int
	After   string
}

// Included is a row a reference field points at.
type Included struct {
	Collection Ref
	Row        Row
}

// Page is a page of rows.
type Page struct {
	Rows     []Row
	Included []Included
	Next     string
}

// Limits.
const (
	DefaultLimit = 50
	MaxLimit     = 1000
	MaxIDs       = 1000
)

// MaxInclude bounds the rows include fetches per field.
const MaxInclude = 500

// Measure is one aggregate.
type Measure struct {
	Op    string // count, sum, avg, min, max
	Field string
	As    string
}

// Join joins the rows of another collection of the same app that refer
// to the same row as each aggregated row does.
type Join struct {
	Collection string    // the other collection, same app
	On         [2]string // [this collection's ref field, the other collection's ref field]; both refer to the same collection
	Where      any       // a filter on the joined collection's rows, as Query.Where
	Against    []Against // comparisons with the joined row
}

// Against compares a field of the row with one of the joined row.
type Against struct {
	Field  string // of the aggregated row
	Op     string // eq, lt, lte, gt, gte
	Joined string // of the joined row
}

// Aggregate is grouped aggregates over the rows the actor may read.
type Aggregate struct {
	Collection Ref
	Spaces     [][16]byte
	Where      any
	Join       *Join
	GroupBy    []string
	Measures   []Measure
	OrderBy    []Order
	Limit      int
}

// Group is one group of an aggregate.
type Group struct {
	Group  api.Values
	Values api.Values
}

// HistoryEntry is one change of a row.
type HistoryEntry struct {
	Rev     uint64
	At      time.Time
	By      string
	Changes map[string]FieldChange
}

// FieldChange is a field's value before and after; Set tells absent from
// null.
type FieldChange struct {
	Before, After       api.Value
	HasBefore, HasAfter bool
}

// Space is a space as a caller sees it.
type Space struct {
	ID        [16]byte
	Slug      string
	Name      string
	Kind      string
	Owner     string
	Personal  bool
	CreatedAt time.Time
	Level     api.Level // the caller's
	// Parent is the space it sits in, nil at the top.
	Parent      *[16]byte
	Description string
	Archived    bool
	// Key is short, unique and never changes; references such as ROOK-12
	// start with it. Personal spaces have none.
	Key string
}

// SpaceKind is a kind of space an app contributes.
type SpaceKind struct {
	Kind, App, Label, Description string
}

// PersonalKind is the kind of personal spaces.
const PersonalKind = "personal"

// SpaceRef names a space: by ID, by Slug, or the actor's Personal one.
type SpaceRef struct {
	ID       *[16]byte
	Slug     string
	Personal bool
}

// NewSpace is a space to make.
type NewSpace struct {
	// Key is made from the name when empty.
	Name, Slug, Kind, Description, Key string
	// Parent is the space to make it in, which needs manage there.
	Parent *[16]byte
}

// SpaceChange is what to change about a space; nil fields stay.
type SpaceChange struct {
	Name, Slug, Description *string
	Archived                *bool
	// Parent moves it into another space, which needs manage there;
	// TopLevel moves it out of its parent, which needs manage on the
	// installation.
	Parent   *[16]byte
	TopLevel bool
}

// FieldOp is a change to one field that needs no old value from the
// caller.
type FieldOp struct {
	Field string
	Op    string // increment, append, removeValue, max, unset
	Value api.Value
}

// Insert is a row to insert.
type Insert struct {
	Collection Ref
	Space      *[16]byte
	Values     api.Values
}

// Update changes fields of a row.
type Update struct {
	Collection Ref
	ID         [16]byte
	Patch      api.Values
	Ops        []FieldOp
	IfRev      *uint64
}

// Upsert inserts a row or updates the one whose On fields match.
type Upsert struct {
	Collection Ref
	Space      *[16]byte
	On         []string
	Values     api.Values
}

// Delete deletes a row: to the trash, or for good with Purge.
type Delete struct {
	Collection Ref
	ID         [16]byte
	Purge      bool
	IfRev      *uint64
}

// Restore takes a row out of the trash.
type Restore struct {
	Collection Ref
	ID         [16]byte
}

// Publish is a topic message a batch publishes when it commits. The
// caller checks that the topic is the actor's.
type Publish struct {
	Topic   string
	Payload api.Value
}

// Enqueue is a job a batch enqueues when it commits. The caller checks
// that the kind is the actor's.
type Enqueue struct {
	Kind    string
	Params  api.Values
	Subject string
}

// Op is one write of a batch: exactly one field is set.
type Op struct {
	Insert  *Insert
	Update  *Update
	Upsert  *Upsert
	Delete  *Delete
	Restore *Restore
	Publish *Publish
	Enqueue *Enqueue
}

// Result is what one write gave: a row, a topic seq or a job.
type Result struct {
	Collection Ref
	Row        *Row
	Published  uint64
	Job        *[16]byte
}

// OpError is the failure of one op of a batch.
type OpError struct {
	Index int
	Err   error
}

// Limits of writes.
const (
	MaxBatch      = 500
	MaxImport     = 500
	IdempotentFor = 24 * time.Hour
)

// Import is rows to import in one transaction.
type Import struct {
	Collection Ref
	Space      *[16]byte
	Rows       []api.Values
	Upsert     bool
	On         []string
}

// ImportFailure is a row that was not imported.
type ImportFailure struct {
	Index int
	Err   error
}

// ImportResult is how an import went.
type ImportResult struct {
	Inserted, Updated int
	Failed            []ImportFailure
}

func (e *SchemaError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	msgs := make([]string, len(e.Differences))
	for i, x := range e.Differences {
		msgs[i] = x.String()
	}
	return strings.Join(msgs, "; ")
}

// Unwrap makes it an api.ErrPrecondition.
func (e *SchemaError) Unwrap() error { return api.ErrPrecondition }

func (d Difference) String() string {
	if d.Field != "" {
		return fmt.Sprintf("%s.%s %s", d.Collection, d.Field, d.Description)
	}
	return d.Collection + " " + d.Description
}

func (e *OpError) Error() string { return fmt.Sprintf("ops[%d]: %v", e.Index, e.Err) }

func (e *OpError) Unwrap() error { return e.Err }

// FieldInfo is a field as callers see it.
type FieldInfo struct {
	Name, Type string
	Required   bool
	RefTo      string
	Values     []string // an enum's
}

// Info is a collection as callers see it.
type Info struct {
	Collection   Ref
	Log          bool
	Scope        Scope
	Fields       []FieldInfo
	Trash        bool
	SearchFields []string
	AdminOnly    bool
}

// String is the collection as app.name.
func (r Ref) String() string { return r.Namespace + "." + r.Name }

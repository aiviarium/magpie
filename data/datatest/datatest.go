// Package datatest checks that an implementation of data.Storage behaves
// as the platform's data layer expects. The Postgres storage and the
// SQLite one run the same checks, named by the rules of the spec
// (storage.conformance.one_suite, storage.conformance.check_per_rule).
package datatest

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/filter"
	"github.com/aiviarium/magpie/internal/ids"
)

// SeedRow is a row of a recorded filter case, as it is kept.
type SeedRow struct {
	ID, Space, User [16]byte
	CreatedAt       *time.Time
	CreatedBy       string
	Rev, Seq        uint64
	UpdatedAt       *time.Time
	DeletedAt       *time.Time
	Values          map[string]any // normalized by the collection's fields
}

// Backend is a fresh, migrated, empty backend for one check.
type Backend struct {
	Storage  data.Storage
	Platform api.Facilities
	Signals  data.Signals
	// TrimFeed moves the feed's trimmed-through position, for the check of
	// a position the feed no longer reaches.
	TrimFeed func(ctx context.Context, through uint64) error
	// Seed inserts recorded rows directly, for the filter's recorded cases
	// (storage.conformance.recorded_filter_cases).
	Seed func(ctx context.Context, namespace string, def data.CollectionDef, rows []SeedRow) error
}

// Backing makes a Backend and returns a function that opens another
// handle on it (storage.conformance.fresh_backend,
// storage.conformance.restart_checks).
type Backing func(t *testing.T) (open func() Backend)

// Run runs every check of data.Storage.
func Run(t *testing.T, backing Backing) {
	t.Run("storage.collections.writes.insert_fills", func(t *testing.T) { t.Parallel(); writes(t, backing(t)) })
	t.Run("storage.collections.writes.write_levels", func(t *testing.T) { t.Parallel(); access(t, backing(t)) })
	t.Run("storage.collections.reads.filter_fields", func(t *testing.T) { t.Parallel(); queries(t, backing(t)) })
	t.Run("storage.collections.writes.batch_all_or_nothing", func(t *testing.T) { t.Parallel(); batchAndIdempotency(t, backing(t)) })
	t.Run("storage.collections.writes.upsert_once", func(t *testing.T) { t.Parallel(); concurrentWrites(t, backing(t)) })
	t.Run("storage.collections.writes.sequence_per_group", func(t *testing.T) { t.Parallel(); sequencePerGroup(t, backing(t)) })
	t.Run("storage.collections.writes.references_exist", func(t *testing.T) { t.Parallel(); referencesExist(t, backing(t)) })
	t.Run("storage.collections.writes.references_follow", func(t *testing.T) { t.Parallel(); referencesFollow(t, backing(t)) })
	t.Run("storage.collections.writes.watermark_rises", func(t *testing.T) { t.Parallel(); watermarkRises(t, backing(t)) })
	t.Run("storage.collections.reads.aggregate_against_row", func(t *testing.T) { t.Parallel(); aggregateAgainstRow(t, backing(t)) })
	t.Run("storage.collections.feed.live_from_feed", func(t *testing.T) { t.Parallel(); liveAndFeed(t, backing(t)) })
	t.Run("storage.access.space_parent", func(t *testing.T) { t.Parallel(); spaces(t, backing(t)) })
	t.Run("storage.collections.schema.definition_grows", func(t *testing.T) { t.Parallel(); schemaChanges(t, backing(t)) })
	t.Run("storage.collections.schema.declaration_checked", func(t *testing.T) { t.Parallel(); definitions(t, backing(t)) })
	t.Run("storage.collections.schema.steps", func(t *testing.T) { t.Parallel(); alter(t, backing(t)) })
	t.Run("storage.collections.schema.one_change_at_a_time", func(t *testing.T) { t.Parallel(); concurrentInstalls(t, backing(t)) })
	t.Run("storage.collections.writes.hidden_is_missing", func(t *testing.T) { t.Parallel(); attacks(t, backing(t)) })
	t.Run("storage.conformance.recorded_filter_cases", func(t *testing.T) { t.Parallel(); recordedFilters(t, backing) })
	t.Run("storage.conformance.restart_checks", func(t *testing.T) { t.Parallel(); restart(t, backing(t)) })
}

const tasksManifest = `{
  "spaceKinds": [{"id": "board", "title": "Board", "description": "Work in columns"}],
  "collections": [
    {"name": "tasks", "history": true, "trash": true,
     "entity": {"scheme": "task", "title": "title"},
     "fields": [
      {"name": "n", "type": "sequence"},
      {"name": "title", "type": "text", "required": true, "search": true},
      {"name": "body", "type": "richtext", "search": true},
      {"name": "status", "type": "enum", "values": ["todo", "doing", "done"], "default": "todo",
       "transitions": {"todo": ["doing", "done"], "doing": ["done", "todo"]}},
      {"name": "points", "type": "integer", "min": 0},
      {"name": "weight", "type": "number"},
      {"name": "key", "type": "text", "unique": true},
      {"name": "labels", "type": "refs", "to": "label"},
      {"name": "parent", "type": "ref", "to": "task"},
      {"name": "due", "type": "date"},
      {"name": "at", "type": "datetime"},
      {"name": "meta", "type": "json"},
      {"name": "raw", "type": "bytes"}
     ]},
    {"name": "notes", "scope": "user", "fields": [{"name": "text", "type": "text"}]},
    {"name": "docs", "scope": "global", "fields": [{"name": "title", "type": "text"}]},
    {"name": "events", "kind": "log", "retention": {"days": 30}, "fields": [{"name": "name", "type": "text"}, {"name": "ms", "type": "integer"}]},
    {"name": "secrets", "scope": "global", "access": {"admin": true}, "fields": [{"name": "v", "type": "text"}]}
  ]}`

// hostManifest is a host node's own app: a global collection it writes as
// its only caller.
const hostManifest = `{"collections": [{"name": "docs", "scope": "global", "fields": [{"name": "title", "type": "text"}]}]}`

// chatManifest is an app of conversations: numbered posts of rooms, a
// person's read marks per room, and pins that point at posts.
const chatManifest = `{"collections": [
  {"name": "rooms", "trash": true, "entity": {"scheme": "room", "title": "name"},
   "fields": [{"name": "name", "type": "text"}]},
  {"name": "posts", "fields": [
    {"name": "room", "type": "ref", "collection": "rooms", "to": "room", "onDelete": "cascade"},
    {"name": "n", "type": "sequence", "group": "room"},
    {"name": "body", "type": "text"},
    {"name": "parent", "type": "ref", "collection": "posts", "to": "post", "onDelete": "setNull"}]},
  {"name": "marks", "scope": "user", "unique": [["room"]], "fields": [
    {"name": "room", "type": "ref", "collection": "rooms", "to": "room", "onDelete": "cascade"},
    {"name": "upto", "type": "integer"}]},
  {"name": "watchers", "scope": "global", "unique": [["room", "who"]], "fields": [
    {"name": "room", "type": "ref", "collection": "rooms", "to": "room"},
    {"name": "who", "type": "text"},
    {"name": "upto", "type": "integer"}]},
  {"name": "pins", "fields": [{"name": "post", "type": "ref", "collection": "posts", "to": "post"}]}
]}`

type env struct {
	ctx            context.Context
	b              Backend
	d              data.Storage
	st             api.Facilities
	root, ann, bob api.Actor
	tasks, alone   api.Actor // the tasks app for ann, and serving no one
	space          [16]byte  // ann's board
	tasksRef       data.Ref
}

func setup(t *testing.T, open func() Backend) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	b := open()
	d := b.Storage
	for _, p := range []string{"user:root", "user:ann", "user:bob"} {
		if _, err := b.Platform.Users().Seen(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Install(ctx, "tasks", mustDecl(tasksManifest)); err != nil {
		t.Fatal(err)
	}
	e := &env{ctx: ctx, b: b, d: d, st: b.Platform,
		root: api.Actor{Principal: "user:root"}, ann: api.Actor{Principal: "user:ann"}, bob: api.Actor{Principal: "user:bob"},
		tasks: api.Actor{Principal: "user:ann"}, alone: api.Actor{Principal: "node:tasks"},
		tasksRef: data.Ref{Namespace: "tasks", Name: "tasks"}}
	s, err := d.CreateSpace(ctx, e.ann, data.NewSpace{Name: "Ann's board", Slug: "", Kind: "board"})
	if err != nil {
		t.Fatal(err)
	}
	e.space = s.ID
	return e
}

// chat is the chat app's collections in an env.
type chat struct {
	*env
	rooms, posts, marks, watchers, pins data.Ref
}

func chatSetup(t *testing.T, open func() Backend) *chat {
	t.Helper()
	e := setup(t, open)
	if err := e.d.Install(e.ctx, "chat", mustDecl(chatManifest)); err != nil {
		t.Fatal(err)
	}
	return &chat{env: e,
		rooms:    data.Ref{Namespace: "chat", Name: "rooms"},
		posts:    data.Ref{Namespace: "chat", Name: "posts"},
		marks:    data.Ref{Namespace: "chat", Name: "marks"},
		watchers: data.Ref{Namespace: "chat", Name: "watchers"},
		pins:     data.Ref{Namespace: "chat", Name: "pins"}}
}

// add inserts a row of a chat collection as ann, in ann's board when the
// collection is space-scoped.
func (c *chat) add(t *testing.T, ref data.Ref, vals api.Values) data.Row {
	t.Helper()
	var space *[16]byte
	switch ref.Name {
	case "rooms", "posts", "pins":
		space = &c.space
	}
	r, err := c.d.Insert(c.ctx, c.ann, data.Insert{Collection: ref, Space: space, Values: vals}, "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func roomURI(id [16]byte) string { return "room://" + hex.EncodeToString(id[:]) }
func postURI(id [16]byte) string { return "post://" + hex.EncodeToString(id[:]) }

func spaceURI(id [16]byte) string { return "space://" + hex.EncodeToString(id[:]) }
func rowURI(app, collection string, id [16]byte) string {
	return "row://" + app + "/" + collection + "/" + hex.EncodeToString(id[:])
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func is(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

func (e *env) insert(t *testing.T, a api.Actor, vals api.Values) data.Row {
	t.Helper()
	r, err := e.d.Insert(e.ctx, a, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: vals}, "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mustDecl(s string) data.Declarations {
	if strings.HasPrefix(strings.TrimSpace(s), "[") {
		s = `{"collections":` + s + `}`
	}
	d, err := data.ParseDeclarations([]byte(s))
	if err != nil {
		panic(err)
	}
	return d
}

// writes keeps rows, their revisions, history, the trash and upserts
// (storage.collections.writes).
func writes(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx := e.ctx
	r := e.insert(t, e.ann, api.Values{"title": "first", "points": int64(3), "labels": []any{"bug", "label://ui", "bug"},
		"due": "2026-12-01", "at": "2026-11-29T10:00:00Z", "meta": map[string]any{"a": int64(1)}, "raw": []byte{0, 1},
		"body": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "text", "text": "hello world"}}}})
	if r.Rev != 1 || r.Values["n"] != int64(1) || r.Values["status"] != "todo" || r.CreatedBy != "user:ann" || *r.Space != e.space {
		t.Fatalf("inserted %+v", r)
	}
	if l := r.Values["labels"].([]any); len(l) != 2 || l[0] != "label://bug" {
		t.Fatalf("labels %v", l)
	}
	if r.Values["due"] != "2026-12-01" || !r.Values["at"].(time.Time).Equal(time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("times %v %v", r.Values["due"], r.Values["at"])
	}
	if m := r.Values["meta"].(map[string]any); m["a"] != int64(1) {
		t.Fatalf("meta %v", m)
	}
	r2 := e.insert(t, e.ann, api.Values{"title": "second"})
	if r2.Values["n"] != int64(2) {
		t.Fatalf("sequence %v", r2.Values["n"])
	}

	_, err := e.d.Insert(ctx, e.ann, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{}}, "")
	is(t, err, api.ErrInvalid, "a required field")
	_, err = e.d.Insert(ctx, e.ann, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "x", "nosuch": 1}}, "")
	is(t, err, api.ErrInvalid, "an unknown field")
	_, err = e.d.Insert(ctx, e.ann, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "x", "points": int64(-1)}}, "")
	is(t, err, api.ErrInvalid, "under min")
	_, err = e.d.Insert(ctx, e.ann, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "x", "status": "nope"}}, "")
	is(t, err, api.ErrInvalid, "no enum value")
	_, err = e.d.Insert(ctx, e.ann, data.Insert{Collection: e.tasksRef, Values: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrInvalid, "no space")

	// Unique.
	e.insert(t, e.ann, api.Values{"title": "k", "key": "K1"})
	_, err = e.d.Insert(ctx, e.ann, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "k2", "key": "K1"}}, "")
	is(t, err, api.ErrExists, "a unique field")

	// Update: patch, ops, ifRev, transitions.
	one := uint64(1)
	u, err := e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"status": "doing"},
		Ops: []data.FieldOp{{Field: "points", Op: "increment", Value: int64(2)}, {Field: "labels", Op: "append", Value: "perf"},
			{Field: "labels", Op: "removeValue", Value: "bug"}, {Field: "due", Op: "unset"}}, IfRev: &one}, "")
	if err != nil {
		t.Fatal(err)
	}
	if u.Rev != 2 || u.Values["points"] != int64(5) || u.Values["due"] != nil || u.UpdatedBy != "user:ann" {
		t.Fatalf("updated %+v", u)
	}
	if l := u.Values["labels"].([]any); len(l) != 2 || l[0] != "label://ui" || l[1] != "label://perf" {
		t.Fatalf("labels %v", l)
	}
	_, err = e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"title": "x"}, IfRev: &one}, "")
	is(t, err, api.ErrConflict, "a stale rev")
	if err == nil || !strings.Contains(err.Error(), "revision 2") {
		t.Fatalf("the conflict names the current revision: %v", err)
	}
	must[data.Row](t)(e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"status": "done"}}, ""))
	_, err = e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"status": "todo"}}, "")
	is(t, err, api.ErrInvalid, "out of a terminal state")
	_, err = e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"title": nil}}, "")
	is(t, err, api.ErrInvalid, "clearing a required field")
	_, err = e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"points": int64(1)},
		Ops: []data.FieldOp{{Field: "points", Op: "increment", Value: int64(1)}}}, "")
	is(t, err, api.ErrInvalid, "a field in patch and ops")
	_, err = e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: r2.ID, Ops: []data.FieldOp{{Field: "points", Op: "increment", Value: int64(1)}}}, "")
	is(t, err, api.ErrInvalid, "incrementing null")
	_, err = e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"n": int64(9)}}, "")
	is(t, err, api.ErrInvalid, "writing a sequence")

	// History, newest first.
	h, _, err := e.d.History(ctx, e.ann, e.tasksRef, r.ID, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 3 || h[0].Rev != 3 || h[2].Rev != 1 || h[0].By != "user:ann" {
		t.Fatalf("history %+v", h)
	}
	if c := h[1].Changes["status"]; c.Before != "todo" || c.After != "doing" {
		t.Fatalf("status change %+v", c)
	}
	if c := h[1].Changes["due"]; !c.HasBefore || c.HasAfter {
		t.Fatalf("unset due %+v", c)
	}
	h1, next, err := e.d.History(ctx, e.ann, e.tasksRef, r.ID, 2, "")
	if err != nil || len(h1) != 2 || next == "" {
		t.Fatalf("a page of history: %v %v %q", h1, err, next)
	}
	h2, next, _ := e.d.History(ctx, e.ann, e.tasksRef, r.ID, 2, next)
	if len(h2) != 1 || h2[0].Rev != 1 || next != "" {
		t.Fatalf("the next page %+v %q", h2, next)
	}

	// Upsert on a unique field.
	up := must[data.Row](t)(e.d.Upsert(ctx, e.ann, data.Upsert{Collection: e.tasksRef, Space: &e.space, On: []string{"key"}, Values: api.Values{"key": "K1", "title": "kk"}}, ""))
	if up.Values["title"] != "kk" || up.Rev != 2 {
		t.Fatalf("upsert updated %+v", up)
	}
	nw := must[data.Row](t)(e.d.Upsert(ctx, e.ann, data.Upsert{Collection: e.tasksRef, Space: &e.space, On: []string{"key"}, Values: api.Values{"key": "K2", "title": "new"}}, ""))
	if nw.ID == up.ID || nw.Rev != 1 {
		t.Fatalf("upsert inserted %+v", nw)
	}
	_, err = e.d.Upsert(ctx, e.ann, data.Upsert{Collection: e.tasksRef, Space: &e.space, On: []string{"title"}, Values: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrInvalid, "upsert on no unique key")

	// Trash, restore, purge.
	del := must[data.Row](t)(e.d.Delete(ctx, e.ann, data.Delete{Collection: e.tasksRef, ID: r2.ID}))
	if del.DeletedAt == nil {
		t.Fatal("not in the trash")
	}
	if got := must[[]data.Row](t)(e.d.Get(ctx, e.ann, e.tasksRef, [][16]byte{r2.ID}, false)); len(got) != 0 {
		t.Fatal("a trashed row is got")
	}
	if got := must[[]data.Row](t)(e.d.Get(ctx, e.ann, e.tasksRef, [][16]byte{r2.ID}, true)); len(got) != 1 {
		t.Fatal("a trashed row is not got with trashed")
	}
	tr := must[data.Page](t)(e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, Trashed: true}))
	if len(tr.Rows) != 1 || tr.Rows[0].ID != r2.ID {
		t.Fatalf("the trash %+v", tr.Rows)
	}
	_, err = e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: r2.ID, Patch: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrNotFound, "updating a trashed row")
	res := must[data.Row](t)(e.d.Restore(ctx, e.ann, data.Restore{Collection: e.tasksRef, ID: r2.ID}))
	if res.DeletedAt != nil {
		t.Fatal("not restored")
	}
	must[data.Row](t)(e.d.Purge(ctx, e.ann, e.tasksRef, r2.ID))
	_, err = e.d.Restore(ctx, e.ann, data.Restore{Collection: e.tasksRef, ID: r2.ID})
	is(t, err, api.ErrNotFound, "restoring a purged row")
}

// access checks who may read and write what (storage.collections.writes.write_levels,
// storage.access, storage.collections.writes.hidden_is_missing).
func access(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx := e.ctx
	r := e.insert(t, e.ann, api.Values{"title": "private"})

	// Bob holds nothing on ann's board.
	p := must[data.Page](t)(e.d.Find(ctx, e.bob, data.Query{Collection: e.tasksRef}))
	if len(p.Rows) != 0 {
		t.Fatal("bob reads ann's rows")
	}
	if n := must[uint64](t)(e.d.Count(ctx, e.bob, data.Query{Collection: e.tasksRef})); n != 0 {
		t.Fatal("bob counts ann's rows")
	}
	if got := must[[]data.Row](t)(e.d.Get(ctx, e.bob, e.tasksRef, [][16]byte{r.ID}, false)); len(got) != 0 {
		t.Fatal("bob gets ann's row")
	}
	_, err := e.d.Insert(ctx, e.bob, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrNotFound, "bob writes in a space he cannot see")
	_, err = e.d.Update(ctx, e.bob, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrNotFound, "bob updates a row he cannot see")
	_, _, err = e.d.History(ctx, e.bob, e.tasksRef, r.ID, 0, "")
	is(t, err, api.ErrNotFound, "bob reads a row's history")

	// With view, bob reads but does not write.
	must[api.ResourceGrant](t)(e.st.Access().Grant(ctx, api.ResourceGrant{Resource: spaceURI(e.space), Principal: "user:bob", Level: api.LevelView}))
	if p := must[data.Page](t)(e.d.Find(ctx, e.bob, data.Query{Collection: e.tasksRef})); len(p.Rows) != 1 {
		t.Fatal("bob with view does not read")
	}
	_, err = e.d.Update(ctx, e.bob, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrDenied, "bob with view updates")
	_, err = e.d.Insert(ctx, e.bob, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrDenied, "bob with view inserts")
	// With use, he writes but does not purge.
	must[api.ResourceGrant](t)(e.st.Access().Grant(ctx, api.ResourceGrant{Resource: spaceURI(e.space), Principal: "user:bob", Level: api.LevelUse}))
	must[data.Row](t)(e.d.Update(ctx, e.bob, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"title": "bob's"}}, ""))
	_, err = e.d.Delete(ctx, e.bob, data.Delete{Collection: e.tasksRef, ID: r.ID, Purge: true})
	is(t, err, api.ErrDenied, "bob with use purges")

	// The root is an administrator.
	if p := must[data.Page](t)(e.d.Find(ctx, e.root, data.Query{Collection: e.tasksRef})); len(p.Rows) != 1 {
		t.Fatal("the administrator does not read")
	}

	// User rows are each person's own.
	notes := data.Ref{Namespace: "tasks", Name: "notes"}
	must[data.Row](t)(e.d.Insert(ctx, e.ann, data.Insert{Collection: notes, Values: api.Values{"text": "ann's"}}, ""))
	must[data.Row](t)(e.d.Insert(ctx, e.bob, data.Insert{Collection: notes, Values: api.Values{"text": "bob's"}}, ""))
	for _, c := range []struct {
		a    api.Actor
		want string
	}{{e.ann, "ann's"}, {e.bob, "bob's"}, {e.tasks, "ann's"}} {
		p := must[data.Page](t)(e.d.Find(ctx, c.a, data.Query{Collection: notes}))
		if len(p.Rows) != 1 || p.Rows[0].Values["text"] != c.want {
			t.Fatalf("%v reads notes %+v", c.a, p.Rows)
		}
	}
	_, err = e.d.Insert(ctx, e.alone, data.Insert{Collection: notes, Values: api.Values{"text": "x"}}, "")
	is(t, err, api.ErrDenied, "an app serving no one writes a user row")

	// Global rows: everyone may use them; the maker owns theirs.
	docs := data.Ref{Namespace: "tasks", Name: "docs"}
	doc := must[data.Row](t)(e.d.Insert(ctx, e.ann, data.Insert{Collection: docs, Values: api.Values{"title": "handbook"}}, ""))
	if p := must[data.Page](t)(e.d.Find(ctx, e.bob, data.Query{Collection: docs})); len(p.Rows) != 1 {
		t.Fatal("bob does not read a global row")
	}
	if lv := must[api.Level](t)(e.st.Access().Level(ctx, "user:ann", rowURI("tasks", "docs", doc.ID))); lv != api.LevelManage {
		t.Fatalf("ann's level on her global row: %v", lv)
	}
	// Once an administrator narrows the container, record grants count.
	if err := e.st.Access().Revoke(ctx, data.AppURI("tasks"), "*"); err != nil {
		t.Fatal(err)
	}
	if p := must[data.Page](t)(e.d.Find(ctx, e.bob, data.Query{Collection: docs})); len(p.Rows) != 0 {
		t.Fatal("bob reads a global row without a grant")
	}
	if p := must[data.Page](t)(e.d.Find(ctx, e.ann, data.Query{Collection: docs})); len(p.Rows) != 1 {
		t.Fatal("ann does not read the row she owns")
	}
	must[api.ResourceGrant](t)(e.st.Access().Grant(ctx, api.ResourceGrant{Resource: rowURI("tasks", "docs", doc.ID), Principal: "user:bob", Level: api.LevelView}))
	if p := must[data.Page](t)(e.d.Find(ctx, e.bob, data.Query{Collection: docs})); len(p.Rows) != 1 {
		t.Fatal("bob does not read a global row granted to him")
	}
	_, err = e.d.Update(ctx, e.bob, data.Update{Collection: docs, ID: doc.ID, Patch: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrDenied, "bob with view on a global row")

	// An app's node holds every row of its own namespace; another node
	// reaches what its grants give, here nothing.
	if p := must[data.Page](t)(e.d.Find(ctx, e.alone, data.Query{Collection: e.tasksRef})); len(p.Rows) != 1 {
		t.Fatal("the app's node does not read its rows")
	}
	other := api.Actor{Principal: "node:other"}
	if p := must[data.Page](t)(e.d.Find(ctx, other, data.Query{Collection: e.tasksRef})); len(p.Rows) != 0 {
		t.Fatalf("another app's node reads tasks: %+v", p.Rows)
	}
	_, err = e.d.Insert(ctx, other, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "x"}}, "")
	if !errors.Is(err, api.ErrDenied) && !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("another app's node writes tasks: %v", err)
	}

	// A host node's id has dots; its app namespace writes them as dashes.
	if err := e.d.Install(ctx, "host-0a1b", mustDecl(hostManifest)); err != nil {
		t.Fatal(err)
	}
	host := api.Actor{Principal: "node:host.0a1b"}
	hostDocs := data.Ref{Namespace: "host-0a1b", Name: "docs"}
	must[data.Row](t)(e.d.Insert(ctx, host, data.Insert{Collection: hostDocs, Values: api.Values{"title": "by its host"}}, ""))
	if p := must[data.Page](t)(e.d.Find(ctx, host, data.Query{Collection: hostDocs})); len(p.Rows) != 1 {
		t.Fatalf("the host does not read its global row: %+v", p.Rows)
	}

	// Collections for administrators.
	sec := data.Ref{Namespace: "tasks", Name: "secrets"}
	_, err = e.d.Find(ctx, e.ann, data.Query{Collection: sec})
	is(t, err, api.ErrDenied, "ann reads an administrators' collection")
	must[data.Row](t)(e.d.Insert(ctx, e.root, data.Insert{Collection: sec, Values: api.Values{"v": "x"}}, ""))
	must[data.Page](t)(e.d.Find(ctx, e.alone, data.Query{Collection: sec}))
	_, err = e.d.Find(ctx, e.tasks, data.Query{Collection: sec})
	is(t, err, api.ErrDenied, "the app for ann reads an administrators' collection")

	// Magpie's own namespace is not written here.
	_, err = e.d.Insert(ctx, e.root, data.Insert{Collection: data.Ref{Namespace: data.Magpie, Name: "anything"}, Values: api.Values{}}, "")
	is(t, err, api.ErrDenied, "writing data.Magpie's collections")

	// A disabled person reaches nothing.
	u := must[api.User](t)(e.st.Users().GetByPrincipal(ctx, "user:bob"))
	must[api.User](t)(e.st.Users().SetDisabled(ctx, u.ID, true))
	_, err = e.d.Find(ctx, e.bob, data.Query{Collection: e.tasksRef})
	is(t, err, api.ErrDenied, "a disabled person")
}

// queries checks filters, orders, cursors, search, includes and
// aggregates (storage.collections.reads).
func queries(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx := e.ctx
	parent := e.insert(t, e.ann, api.Values{"title": "the parent"})
	for i, title := range []string{"alpha apples", "beta bananas", "gamma grapes", "delta dates", "epsilon eggs"} {
		vals := api.Values{"title": title, "points": int64(i), "weight": float64(i) / 2, "parent": "task://" + filter.FormatUUID(parent.ID)}
		if i%2 == 0 {
			vals["status"] = "doing"
		}
		e.insert(t, e.ann, vals)
	}
	q := data.Query{Collection: e.tasksRef, Where: map[string]any{"points": map[string]any{"gte": int64(2)}},
		OrderBy: []data.Order{{Field: "points", Descending: true}}, Limit: 2}
	p := must[data.Page](t)(e.d.Find(ctx, e.ann, q))
	if len(p.Rows) != 2 || p.Rows[0].Values["title"] != "epsilon eggs" || p.Next == "" {
		t.Fatalf("page 1 %+v", p)
	}
	q.After = p.Next
	p = must[data.Page](t)(e.d.Find(ctx, e.ann, q))
	if len(p.Rows) != 1 || p.Rows[0].Values["title"] != "gamma grapes" || p.Next != "" {
		t.Fatalf("page 2 %+v", p)
	}
	p = must[data.Page](t)(e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, Where: map[string]any{"or": []any{
		map[string]any{"status": "doing"}, map[string]any{"title": map[string]any{"in": []any{"beta bananas"}}}}}}))
	if len(p.Rows) != 4 {
		t.Fatalf("or %d", len(p.Rows))
	}
	p = must[data.Page](t)(e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, Search: "grapes"}))
	if len(p.Rows) != 1 || p.Rows[0].Values["title"] != "gamma grapes" {
		t.Fatalf("search %+v", p.Rows)
	}
	p = must[data.Page](t)(e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, Select: []string{"title"}, Include: []string{"parent"}, Limit: 1,
		OrderBy: []data.Order{{Field: "n", Descending: true}}}))
	if len(p.Rows[0].Values) != 1 || len(p.Included) != 1 || p.Included[0].Row.ID != parent.ID {
		t.Fatalf("select and include %+v", p)
	}
	_, err := e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, Where: map[string]any{"nosuch": 1}})
	is(t, err, api.ErrInvalid, "an unknown field")
	_, err = e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, OrderBy: []data.Order{{Field: "meta"}}})
	is(t, err, api.ErrInvalid, "ordering by json")
	_, err = e.d.Find(ctx, e.ann, data.Query{Collection: data.Ref{Namespace: "tasks", Name: "nosuch"}})
	is(t, err, api.ErrNotFound, "no collection")
	if n := must[uint64](t)(e.d.Count(ctx, e.ann, data.Query{Collection: e.tasksRef, Where: map[string]any{"status": "doing"}})); n != 3 {
		t.Fatalf("count %d", n)
	}
	g := must[[]data.Group](t)(e.d.Aggregate(ctx, e.ann, data.Aggregate{Collection: e.tasksRef, GroupBy: []string{"status"},
		Measures: []data.Measure{{Op: "count", As: "n"}, {Op: "sum", Field: "points", As: "points"}, {Op: "avg", Field: "weight", As: "w"}, {Op: "max", Field: "title", As: "last"}},
		OrderBy:  []data.Order{{Field: "n", Descending: true}}}))
	if len(g) != 2 || g[0].Group["status"] != "doing" || g[0].Values["n"] != int64(3) || g[0].Values["points"] != int64(6) ||
		g[1].Values["points"] != int64(4) || g[0].Values["last"] != "gamma grapes" {
		t.Fatalf("aggregate %+v", g)
	}
	_, err = e.d.Aggregate(ctx, e.ann, data.Aggregate{Collection: e.tasksRef, Measures: []data.Measure{{Op: "sum", Field: "title", As: "x"}}})
	is(t, err, api.ErrInvalid, "a sum of text")
	if g := must[[]data.Group](t)(e.d.Aggregate(ctx, e.bob, data.Aggregate{Collection: e.tasksRef, Measures: []data.Measure{{Op: "count", As: "n"}}})); len(g) != 1 || g[0].Values["n"] != int64(0) {
		t.Fatalf("bob's aggregate %+v", g)
	}
	cs := must[[]data.Info](t)(e.d.Collections(ctx, "tasks"))
	if len(cs) != 5 {
		t.Fatalf("collections %d", len(cs))
	}
}

// sequencePerGroup checks a sequence numbered per a group
// (storage.collections.writes.sequence_per_group).
func sequencePerGroup(t *testing.T, open func() Backend) {
	c := chatSetup(t, open)
	ctx := c.ctx
	a := c.add(t, c.rooms, api.Values{"name": "a"})
	b := c.add(t, c.rooms, api.Values{"name": "b"})
	var rows []data.Row
	var ns []int64
	for _, room := range []data.Row{a, a, a, b, b} {
		r := c.add(t, c.posts, api.Values{"room": roomURI(room.ID), "body": "x"})
		rows, ns = append(rows, r), append(ns, r.Values["n"].(int64))
	}
	if want := []int64{1, 2, 3, 1, 2}; !slices.Equal(ns, want) {
		t.Fatalf("numbers %v, want %v", ns, want)
	}
	// A purged row's number is not given again.
	must[data.Row](t)(c.d.Delete(ctx, c.ann, data.Delete{Collection: c.posts, ID: rows[2].ID, Purge: true}))
	if n := c.add(t, c.posts, api.Values{"room": roomURI(a.ID), "body": "x"}).Values["n"]; n != int64(4) {
		t.Fatalf("after a purge: %v", n)
	}
	// No group is no row.
	_, err := c.d.Insert(ctx, c.ann, data.Insert{Collection: c.posts, Space: &c.space, Values: api.Values{"body": "x"}}, "")
	is(t, err, api.ErrInvalid, "a post with no room")
	// The group does not move.
	first := c.add(t, c.posts, api.Values{"room": roomURI(b.ID), "body": "x"})
	_, err = c.d.Update(ctx, c.ann, data.Update{Collection: c.posts, ID: first.ID, Patch: api.Values{"room": roomURI(a.ID)}}, "")
	is(t, err, api.ErrInvalid, "moving a post's room")
}

// referencesExist checks that a reference names a row that exists
// (storage.collections.writes.references_exist).
func referencesExist(t *testing.T, open func() Backend) {
	c := chatSetup(t, open)
	ctx := c.ctx
	missing := roomURI(ids.New())
	_, err := c.d.Insert(ctx, c.ann, data.Insert{Collection: c.posts, Space: &c.space, Values: api.Values{"room": missing, "body": "x"}}, "")
	is(t, err, api.ErrNotFound, "a post of no room")
	room := c.add(t, c.rooms, api.Values{"name": "r"})
	must[data.Row](t)(c.d.Delete(ctx, c.ann, data.Delete{Collection: c.rooms, ID: room.ID}))
	_, err = c.d.Insert(ctx, c.ann, data.Insert{Collection: c.posts, Space: &c.space, Values: api.Values{"room": roomURI(room.ID), "body": "x"}}, "")
	is(t, err, api.ErrNotFound, "a post of a room in the trash")
	other := c.add(t, c.rooms, api.Values{"name": "o"})
	mark := c.add(t, c.marks, api.Values{"room": roomURI(other.ID)})
	_, err = c.d.Update(ctx, c.ann, data.Update{Collection: c.marks, ID: mark.ID, Patch: api.Values{"room": missing}}, "")
	is(t, err, api.ErrNotFound, "an update to no room")
}

// referencesFollow checks what references do when their row is removed for
// good (storage.collections.writes.references_follow).
func referencesFollow(t *testing.T, open func() Backend) {
	c := chatSetup(t, open)
	ctx := c.ctx
	room := c.add(t, c.rooms, api.Values{"name": "r"})
	p := c.add(t, c.posts, api.Values{"room": roomURI(room.ID), "body": "p"})
	reply := c.add(t, c.posts, api.Values{"room": roomURI(room.ID), "body": "re", "parent": postURI(p.ID)})
	mark := c.add(t, c.marks, api.Values{"room": roomURI(room.ID), "upto": int64(1)})
	pin := c.add(t, c.pins, api.Values{"post": postURI(p.ID)})

	// Restrict: the purge is refused, and nothing changed.
	_, err := c.d.Delete(ctx, c.ann, data.Delete{Collection: c.posts, ID: p.ID, Purge: true})
	is(t, err, api.ErrConflict, "a pinned post")
	if err == nil || !strings.Contains(err.Error(), "1 rows") {
		t.Fatalf("the conflict names the rows: %v", err)
	}
	if got := must[[]data.Row](t)(c.d.Get(ctx, c.ann, c.posts, [][16]byte{p.ID}, false)); len(got) != 1 {
		t.Fatal("the pinned post is gone")
	}
	must[data.Row](t)(c.d.Delete(ctx, c.ann, data.Delete{Collection: c.pins, ID: pin.ID, Purge: true}))

	// Set null: the reply stays, without its parent, at a new revision.
	before := reply.Rev
	must[data.Row](t)(c.d.Delete(ctx, c.ann, data.Delete{Collection: c.posts, ID: p.ID, Purge: true}))
	got := must[[]data.Row](t)(c.d.Get(ctx, c.ann, c.posts, [][16]byte{reply.ID}, false))
	if len(got) != 1 || got[0].Values["parent"] != nil || got[0].Rev != before+1 {
		t.Fatalf("the reply after its parent went: %+v", got)
	}

	// Cascade: the room's posts and ann's mark go with it.
	must[data.Row](t)(c.d.Delete(ctx, c.ann, data.Delete{Collection: c.rooms, ID: room.ID, Purge: true}))
	if got := must[[]data.Row](t)(c.d.Get(ctx, c.ann, c.posts, [][16]byte{reply.ID}, false)); len(got) != 0 {
		t.Fatalf("the post after its room went: %+v", got)
	}
	if got := must[[]data.Row](t)(c.d.Get(ctx, c.ann, c.marks, [][16]byte{mark.ID}, false)); len(got) != 0 {
		t.Fatalf("the mark after its room went: %+v", got)
	}
}

// watermarkRises checks that a max op only moves a field forward
// (storage.collections.writes.watermark_rises).
func watermarkRises(t *testing.T, open func() Backend) {
	c := chatSetup(t, open)
	ctx := c.ctx
	room := c.add(t, c.rooms, api.Values{"name": "r"})
	mark := c.add(t, c.marks, api.Values{"room": roomURI(room.ID)})
	raise := func(id [16]byte, v int64) data.Row {
		return must[data.Row](t)(c.d.Update(ctx, c.ann, data.Update{Collection: c.marks, ID: id,
			Ops: []data.FieldOp{{Field: "upto", Op: "max", Value: v}}}, ""))
	}
	if r := raise(mark.ID, 5); r.Values["upto"] != int64(5) {
		t.Fatalf("max on an unset field: %+v", r)
	}
	if r := raise(mark.ID, 3); r.Values["upto"] != int64(5) {
		t.Fatalf("max went back: %+v", r)
	}
	if r := raise(mark.ID, 7); r.Values["upto"] != int64(7) {
		t.Fatalf("max did not rise: %+v", r)
	}
	post := c.add(t, c.posts, api.Values{"room": roomURI(room.ID), "body": "x"})
	_, err := c.d.Update(ctx, c.ann, data.Update{Collection: c.posts, ID: post.ID,
		Ops: []data.FieldOp{{Field: "body", Op: "max", Value: "y"}}}, "")
	is(t, err, api.ErrInvalid, "max on text")
}

// aggregateAgainstRow checks an aggregate joined on a shared reference
// (storage.collections.reads.aggregate_against_row).
func aggregateAgainstRow(t *testing.T, open func() Backend) {
	c := chatSetup(t, open)
	ctx := c.ctx
	a := c.add(t, c.rooms, api.Values{"name": "a"})
	b := c.add(t, c.rooms, api.Values{"name": "b"})
	none := c.add(t, c.rooms, api.Values{"name": "none"})
	for range 5 {
		c.add(t, c.posts, api.Values{"room": roomURI(a.ID), "body": "x"})
	}
	for range 3 {
		c.add(t, c.posts, api.Values{"room": roomURI(b.ID), "body": "x"})
	}
	c.add(t, c.posts, api.Values{"room": roomURI(none.ID), "body": "x"})
	c.add(t, c.marks, api.Values{"room": roomURI(a.ID), "upto": int64(2)})
	c.add(t, c.marks, api.Values{"room": roomURI(b.ID), "upto": int64(3)})
	// Another person's marks are not ann's.
	if _, err := c.d.Insert(ctx, c.bob, data.Insert{Collection: c.marks, Values: api.Values{"room": roomURI(a.ID), "upto": int64(10)}}, ""); err != nil {
		t.Fatal(err)
	}
	g := must[[]data.Group](t)(c.d.Aggregate(ctx, c.ann, data.Aggregate{Collection: c.posts,
		Join:    &data.Join{Collection: "marks", On: [2]string{"room", "room"}, Against: []data.Against{{Field: "n", Op: "gt", Joined: "upto"}}},
		GroupBy: []string{"room"}, Measures: []data.Measure{{Op: "count", As: "n"}}}))
	if len(g) != 1 || g[0].Group["room"] != roomURI(a.ID) || g[0].Values["n"] != int64(3) {
		t.Fatalf("the joined aggregate: %+v", g)
	}
	// The join's own filter picks whose mark counts.
	if _, err := c.d.Insert(ctx, c.ann, data.Insert{Collection: c.watchers,
		Values: api.Values{"room": roomURI(a.ID), "who": "ann", "upto": int64(2)}}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.d.Insert(ctx, c.bob, data.Insert{Collection: c.watchers,
		Values: api.Values{"room": roomURI(a.ID), "who": "bob", "upto": int64(4)}}, ""); err != nil {
		t.Fatal(err)
	}
	for _, wk := range []struct {
		who  string
		want int64
	}{{"ann", 3}, {"bob", 1}} {
		g := must[[]data.Group](t)(c.d.Aggregate(ctx, c.ann, data.Aggregate{Collection: c.posts,
			Join:    &data.Join{Collection: "watchers", On: [2]string{"room", "room"}, Where: map[string]any{"who": wk.who}, Against: []data.Against{{Field: "n", Op: "gt", Joined: "upto"}}},
			GroupBy: []string{"room"}, Measures: []data.Measure{{Op: "count", As: "n"}}}))
		if len(g) != 1 || g[0].Values["n"] != wk.want {
			t.Fatalf("%s's joined aggregate: %+v", wk.who, g)
		}
	}
}

// batchAndIdempotency checks batches and idempotency keys
// (storage.collections.writes.batch_all_or_nothing, storage.collections.writes.idempotent_writes).
func batchAndIdempotency(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx := e.ctx
	ops := []data.Op{
		{Insert: &data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "one"}}},
		{Publish: &data.Publish{Topic: "tasks.changed", Payload: map[string]any{"x": int64(1)}}},
		{Enqueue: &data.Enqueue{Kind: "tasks.index", Params: api.Values{"a": "b"}}},
	}
	rs, err := e.d.Batch(ctx, e.alone, ops, "")
	if err != nil {
		t.Fatal(err)
	}
	if rs[0].Row == nil || rs[1].Published == 0 || rs[2].Job == nil {
		t.Fatalf("results %+v", rs)
	}
	j := must[api.Job](t)(e.st.Jobs().Get(ctx, *rs[2].Job))
	if j.Kind != "tasks.index" {
		t.Fatalf("job %+v", j)
	}
	// One failing op rolls back every one.
	before := must[uint64](t)(e.d.Count(ctx, e.ann, data.Query{Collection: e.tasksRef}))
	_, err = e.d.Batch(ctx, e.tasks, []data.Op{
		{Insert: &data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "two"}}},
		{Insert: &data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{}}},
	}, "")
	var oe *data.OpError
	if !errors.As(err, &oe) || oe.Index != 1 || !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a failing op: %v", err)
	}
	if after := must[uint64](t)(e.d.Count(ctx, e.ann, data.Query{Collection: e.tasksRef})); after != before {
		t.Fatal("a failed batch wrote")
	}
	_, err = e.d.Batch(ctx, e.ann, ops[1:2], "")
	is(t, err, api.ErrDenied, "a person publishes in a batch")

	// Idempotency keys.
	in := data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "keyed"}}
	a := must[data.Row](t)(e.d.Insert(ctx, e.ann, in, "k1"))
	b := must[data.Row](t)(e.d.Insert(ctx, e.ann, in, "k1"))
	if a.ID != b.ID {
		t.Fatal("a repeat with the key inserted again")
	}
	in.Values = api.Values{"title": "other"}
	_, err = e.d.Insert(ctx, e.ann, in, "k1")
	is(t, err, api.ErrInvalid, "another request with the key")
	c := must[data.Row](t)(e.d.Insert(ctx, e.bob, data.Insert{Collection: data.Ref{Namespace: "tasks", Name: "notes"}, Values: api.Values{"text": "x"}}, "k1"))
	if c.ID == a.ID {
		t.Fatal("keys are not each caller's own")
	}
	// Concurrent repeats make one row.
	var wg sync.WaitGroup
	ids := make([][16]byte, 8)
	errs := make([]error, 8)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.d.Insert(ctx, e.ann, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "race"}}, "k2")
			ids[i], errs[i] = r.ID, err
		}()
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("concurrent keyed inserts: %v %v", errs[i], ids)
		}
	}
	// Import: the rows that fail are reported, the rest commit.
	ir := must[data.ImportResult](t)(e.d.Import(ctx, e.ann, data.Import{Collection: e.tasksRef, Space: &e.space,
		Rows: []api.Values{{"title": "i1", "key": "I1"}, {"key": "bad"}, {"title": "i3", "key": "I1"}, {"title": "i4"}}}))
	if ir.Inserted != 2 || len(ir.Failed) != 2 || ir.Failed[0].Index != 1 || !errors.Is(ir.Failed[1].Err, api.ErrExists) {
		t.Fatalf("import %+v", ir)
	}
	ir = must[data.ImportResult](t)(e.d.Import(ctx, e.ann, data.Import{Collection: e.tasksRef, Space: &e.space, Upsert: true, On: []string{"key"},
		Rows: []api.Values{{"title": "i1 again", "key": "I1"}, {"title": "i5", "key": "I5"}}}))
	if ir.Inserted != 1 || ir.Updated != 1 || len(ir.Failed) != 0 {
		t.Fatalf("import upsert %+v", ir)
	}
	_, err = e.d.Import(ctx, e.bob, data.Import{Collection: e.tasksRef, Space: &e.space, Rows: []api.Values{{"title": "x"}}})
	if err != nil {
		t.Fatal(err)
	}
}

// concurrentWrites checks writes at the same time
// (storage.conformance.concurrent_checks, storage.collections.writes.upsert_once,
// storage.collections.writes.no_lost_updates).
func concurrentWrites(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx := e.ctx
	r := e.insert(t, e.ann, api.Values{"title": "counter", "points": int64(0)})
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: r.ID, Ops: []data.FieldOp{{Field: "points", Op: "increment", Value: int64(1)}}}, ""); err != nil {
				t.Error(err)
			}
			if _, err := e.d.Upsert(ctx, e.ann, data.Upsert{Collection: e.tasksRef, Space: &e.space, On: []string{"key"}, Values: api.Values{"key": "once", "title": "u"}}, ""); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got := must[[]data.Row](t)(e.d.Get(ctx, e.ann, e.tasksRef, [][16]byte{r.ID}, false))
	if got[0].Values["points"] != int64(10) || got[0].Rev != 11 {
		t.Fatalf("increments lost: %+v", got[0])
	}
	if n := must[uint64](t)(e.d.Count(ctx, e.ann, data.Query{Collection: e.tasksRef, Where: map[string]any{"key": "once"}})); n != 1 {
		t.Fatalf("concurrent upserts made %d rows", n)
	}
}

// liveAndFeed checks live queries and the change feed
// (storage.collections.feed).
func liveAndFeed(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	a := e.insert(t, e.ann, api.Values{"title": "a", "status": "doing"})
	events := make(chan data.LiveEvent, 16)
	go func() {
		_ = e.d.Live(ctx, e.ann, data.Query{Collection: e.tasksRef, Where: map[string]any{"status": "doing"}}, func(ev data.LiveEvent) error {
			events <- ev
			return nil
		})
	}()
	next := func() data.LiveEvent {
		t.Helper()
		select {
		case ev := <-events:
			return ev
		case <-ctx.Done():
			t.Fatal("no live event")
		}
		return data.LiveEvent{}
	}
	if ev := next(); ev.Page == nil || len(ev.Page.Rows) != 1 || ev.Page.Rows[0].ID != a.ID {
		t.Fatalf("first page %+v", ev)
	}
	b := e.insert(t, e.ann, api.Values{"title": "b", "status": "doing"})
	if ev := next(); ev.Change == nil || ev.Change.Op != "added" || ev.Change.ID != b.ID {
		t.Fatalf("added %+v", ev)
	}
	e.insert(t, e.ann, api.Values{"title": "not matching"})
	must[data.Row](t)(e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: a.ID, Patch: api.Values{"title": "a2"}}, ""))
	if ev := next(); ev.Change == nil || ev.Change.Op != "changed" || ev.Change.Row.Values["title"] != "a2" {
		t.Fatalf("changed %+v", ev)
	}
	must[data.Row](t)(e.d.Update(ctx, e.ann, data.Update{Collection: e.tasksRef, ID: b.ID, Patch: api.Values{"status": "done"}}, ""))
	if ev := next(); ev.Change == nil || ev.Change.Op != "removed" || ev.Change.ID != b.ID {
		t.Fatalf("removed %+v", ev)
	}

	// The feed: the app's own collections, from a position.
	err := e.d.Changes(ctx, e.ann, []data.Ref{e.tasksRef}, nil, func(data.FeedEvent) error { return nil })
	is(t, err, api.ErrDenied, "a person follows the feed")
	zero := uint64(0)
	var got []data.FeedEvent
	fctx, fcancel := context.WithCancel(ctx)
	err = e.d.Changes(fctx, e.alone, []data.Ref{e.tasksRef}, &zero, func(ev data.FeedEvent) error {
		got = append(got, ev)
		if len(got) == 5 {
			fcancel()
		}
		return nil
	})
	fcancel()
	if !errors.Is(err, context.Canceled) || len(got) != 5 {
		t.Fatalf("feed: %v %d", err, len(got))
	}
	if got[0].Op != "insert" || got[0].ID != a.ID || got[3].Op != "update" || got[0].By != "user:ann" || got[0].Row == nil {
		t.Fatalf("feed events %+v", got)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Seq <= got[i-1].Seq {
			t.Fatal("the feed is out of order")
		}
	}
	// A position the feed no longer reaches is out of range.
	if e.b.TrimFeed == nil {
		t.Skip("the backend gives no way to trim the feed")
	}
	if err := e.b.TrimFeed(ctx, 3); err != nil {
		t.Fatal(err)
	}
	err = e.d.Changes(ctx, e.alone, []data.Ref{e.tasksRef}, &zero, func(data.FeedEvent) error { return nil })
	var fe *api.FailureError
	if !errors.As(err, &fe) || fe.Failure.Reason != "data.feed.trimmed" {
		t.Fatalf("a trimmed feed: %v", err)
	}
}

// spaces checks spaces, their kinds, slugs, keys and nesting
// (storage.access.space_parent, storage.access.spaces_kept).
func spaces(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx := e.ctx
	ss := must[[]data.Space](t)(e.d.Spaces(ctx, e.ann))
	if len(ss) != 2 || !ss[0].Personal || ss[0].Slug != "~ann" || ss[0].Owner != "user:ann" || ss[1].ID != e.space || ss[1].Level != api.LevelManage {
		t.Fatalf("ann's spaces %+v", ss)
	}
	bobs := must[[]data.Space](t)(e.d.Spaces(ctx, e.bob))
	if len(bobs) != 1 || !bobs[0].Personal || bobs[0].Owner != "user:bob" {
		t.Fatalf("bob's spaces %+v", bobs)
	}
	// Only the owner reaches a personal space; others find nothing.
	_, err := e.d.Space(ctx, e.bob, data.SpaceRef{Slug: "~ann"})
	is(t, err, api.ErrNotFound, "bob reads ann's personal space")
	_, err = e.d.Space(ctx, e.bob, data.SpaceRef{ID: &e.space})
	is(t, err, api.ErrNotFound, "bob reads ann's board")
	if s := must[data.Space](t)(e.d.Space(ctx, e.ann, data.SpaceRef{Personal: true})); s.ID != ss[0].ID {
		t.Fatal("the personal ref")
	}
	if s := must[data.Space](t)(e.d.Space(ctx, e.ann, data.SpaceRef{Slug: "ann-s-board"})); s.ID != e.space {
		t.Fatalf("by slug %+v", s)
	}
	// Personal spaces hold rows like any other.
	pid := ss[0].ID
	must[data.Row](t)(e.d.Insert(ctx, e.ann, data.Insert{Collection: e.tasksRef, Space: &pid, Values: api.Values{"title": "mine"}}, ""))
	_, err = e.d.Insert(ctx, e.bob, data.Insert{Collection: e.tasksRef, Space: &pid, Values: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrNotFound, "bob writes in ann's personal space")

	_, err = e.d.CreateSpace(ctx, e.bob, data.NewSpace{Name: "Ann's board", Slug: "ann-s-board", Kind: "board"})
	is(t, err, api.ErrExists, "a taken slug")
	s2 := must[data.Space](t)(e.d.CreateSpace(ctx, e.bob, data.NewSpace{Name: "Ann's board", Slug: "", Kind: "board"}))
	if s2.Slug != "ann-s-board-2" || s2.Owner != "user:bob" || s2.Level != api.LevelManage {
		t.Fatalf("a free slug %+v", s2)
	}
	// Keys come from the name, and the next free one is numbered.
	if ss[0].Key != "" || must[data.Space](t)(e.d.Space(ctx, e.ann, data.SpaceRef{ID: &e.space})).Key != "ASB" || s2.Key != "ASB2" {
		t.Fatalf("keys %q %q", ss[0].Key, s2.Key)
	}
	rook := must[data.Space](t)(e.d.CreateSpace(ctx, e.bob, data.NewSpace{Name: "Rook", Kind: "board", Key: "ROOK"}))
	if rook.Key != "ROOK" {
		t.Fatalf("a chosen key %+v", rook)
	}
	_, err = e.d.CreateSpace(ctx, e.bob, data.NewSpace{Name: "Rook again", Kind: "board", Key: "ROOK"})
	is(t, err, api.ErrExists, "a taken key")
	_, err = e.d.CreateSpace(ctx, e.bob, data.NewSpace{Name: "x", Kind: "board", Key: "rook"})
	is(t, err, api.ErrInvalid, "a lowercase key")
	_, err = e.d.CreateSpace(ctx, e.bob, data.NewSpace{Name: "x", Slug: "", Kind: "nosuch"})
	is(t, err, api.ErrInvalid, "an unknown kind")
	_, err = e.d.CreateSpace(ctx, e.bob, data.NewSpace{Name: "x", Slug: "", Kind: data.PersonalKind})
	is(t, err, api.ErrInvalid, "a second personal space")
	_, err = e.d.CreateSpace(ctx, e.bob, data.NewSpace{Name: "x", Slug: "Bad Slug", Kind: "board"})
	is(t, err, api.ErrInvalid, "a bad slug")

	must[api.ResourceGrant](t)(e.st.Access().Grant(ctx, api.ResourceGrant{Resource: spaceURI(e.space), Principal: "user:bob", Level: api.LevelUse}))
	name := "Renamed"
	_, err = e.d.UpdateSpace(ctx, e.bob, e.space, data.SpaceChange{Name: &name})
	is(t, err, api.ErrDenied, "bob renames with use")
	slug := "board"
	u := must[data.Space](t)(e.d.UpdateSpace(ctx, e.ann, e.space, data.SpaceChange{Name: &name, Slug: &slug}))
	if u.Name != "Renamed" || u.Slug != "board" {
		t.Fatalf("renamed %+v", u)
	}
	ks := must[[]data.SpaceKind](t)(e.d.SpaceKinds(ctx))
	if len(ks) != 3 || ks[2].Kind != "board" || ks[2].App != "tasks" || ks[2].Description != "Work in columns" || ks[0].App != "magpie" {
		t.Fatalf("kinds %+v", ks)
	}

	// Spaces in spaces: a project in ann's board, which bob reaches
	// through his grant on the board.
	in := e.space
	proj := must[data.Space](t)(e.d.CreateSpace(ctx, e.ann, data.NewSpace{Name: "Launch", Kind: "project", Parent: &in, Description: " The launch "}))
	if proj.Parent == nil || *proj.Parent != e.space || proj.Description != "The launch" {
		t.Fatalf("a project in the board %+v", proj)
	}
	if got := must[data.Space](t)(e.d.Space(ctx, e.bob, data.SpaceRef{ID: &proj.ID})); got.Level != api.LevelUse {
		t.Fatalf("bob's level in the project, from the board: %v", got.Level)
	}
	_, err = e.d.CreateSpace(ctx, e.bob, data.NewSpace{Name: "Mine", Kind: "project", Parent: &in})
	is(t, err, api.ErrDenied, "bob makes a space in a board he only uses")
	_, err = e.d.CreateSpace(ctx, e.ann, data.NewSpace{Name: "In mine", Kind: "project", Parent: &pid})
	is(t, err, api.ErrInvalid, "a space in a personal space")
	_, err = e.d.UpdateSpace(ctx, e.ann, e.space, data.SpaceChange{Parent: &proj.ID})
	is(t, err, api.ErrInvalid, "the board into its own project")
	archived := true
	a := must[data.Space](t)(e.d.UpdateSpace(ctx, e.ann, proj.ID, data.SpaceChange{Archived: &archived}))
	if !a.Archived {
		t.Fatalf("archived %+v", a)
	}
	_, err = e.d.UpdateSpace(ctx, e.ann, proj.ID, data.SpaceChange{TopLevel: true})
	is(t, err, api.ErrDenied, "ann moves a space to the top without being an administrator")
}

// definitions checks that a declaration is checked before it is installed
// (storage.collections.schema.declaration_checked).
func definitions(t *testing.T, open func() Backend) {
	if err := data.ValidApp("Bad"); err == nil {
		t.Error("a bad app id")
	}
	bad := []string{
		`[{"name": "Bad Name", "fields": []}]`,
		`[{"name": "a", "fields": [{"name": "x", "type": "nosuch"}]}]`,
		`[{"name": "a", "fields": [{"name": "id", "type": "text"}]}]`,
		`[{"name": "a", "fields": [{"name": "x", "type": "text"}, {"name": "x", "type": "text"}]}]`,
		`[{"name": "a", "fields": []}, {"name": "a", "fields": []}]`,
		`[{"name": "a", "fields": [{"name": "e", "type": "enum"}]}]`,
		`[{"name": "a", "fields": [{"name": "e", "type": "enum", "values": ["x"], "transitions": {"y": ["x"]}}]}]`,
		`[{"name": "a", "fields": [{"name": "n", "type": "integer", "search": true}]}]`,
		`[{"name": "a", "fields": [{"name": "v", "type": "vector"}]}]`,
		`[{"name": "a", "fields": [{"name": "s", "type": "text", "pattern": "("}]}]`,
		`[{"name": "a", "fields": [{"name": "s", "type": "integer", "default": "x"}]}]`,
		`[{"name": "a", "indexes": [["nosuch"]], "fields": []}]`,
		`[{"name": "a", "scope": "planet", "fields": []}]`,
		`[{"name": "a", "entity": {"scheme": "space", "title": "t"}, "fields": [{"name": "t", "type": "text"}]}]`,
		`[{"name": "a", "fields": [{"name": "r", "type": "ref", "collection": "nosuch"}]}]`,
		`[{"name": "a", "fields": [{"name": "r", "type": "ref", "onDelete": "cascade"}]}]`,
		`[{"name": "a", "fields": [{"name": "n", "type": "sequence", "group": "nosuch"}]}]`,
	}
	for _, b := range bad {
		if _, err := data.ParseCollections([]byte(b)); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", b, err)
		}
	}
	// A parseable declaration is installed by the backend, not by the
	// parser: a valid one reaches it.
	e := setup(t, open)
	if err := e.d.Install(e.ctx, "ok", mustDecl(`[{"name": "a", "fields": [{"name": "t", "type": "text"}]}]`)); err != nil {
		t.Fatalf("a valid declaration: %v", err)
	}
}

// schemaChanges checks collection declarations, their changes and
// uninstalling (storage.collections.schema).
func schemaChanges(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx := e.ctx
	d := e.d
	v1 := `[{"name": "items", "fields": [{"name": "title", "type": "text"}, {"name": "state", "type": "enum", "values": ["a", "b"]}]}]`
	if err := d.Install(ctx, "shop", mustDecl(v1)); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, "shop", mustDecl(v1)); err != nil {
		t.Fatalf("installing again: %v", err)
	}
	space := must[data.Space](t)(d.CreateSpace(ctx, api.System, data.NewSpace{Name: "S", Kind: "board"}))
	ref := data.Ref{Namespace: "shop", Name: "items"}
	r, err := d.Insert(ctx, api.System, data.Insert{Collection: ref, Space: &space.ID, Values: api.Values{"title": "kept", "state": "a"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	// Additive: a field, an enum value, an index, a new collection.
	v2 := `[{"name": "items", "indexes": [["title"]], "fields": [{"name": "title", "type": "text", "search": true},
		{"name": "state", "type": "enum", "values": ["a", "b", "c"]}, {"name": "price", "type": "number"}]},
		{"name": "orders", "fields": [{"name": "item", "type": "ref"}]}]`
	if err := d.Install(ctx, "shop", mustDecl(v2)); err != nil {
		t.Fatal(err)
	}
	got, err := d.Get(ctx, api.System, ref, [][16]byte{r.ID}, false)
	if err != nil || len(got) != 1 || got[0].Values["title"] != "kept" || got[0].Values["price"] != nil {
		t.Fatalf("the row after an additive change: %+v %v", got, err)
	}
	if p, err := d.Find(ctx, api.System, data.Query{Collection: ref, Search: "kept"}); err != nil || len(p.Rows) != 1 {
		t.Fatalf("search on a field that gained it: %+v %v", p, err)
	}
	// Not additive: each difference is named, and nothing changes.
	for _, c := range []struct{ manifest, names string }{
		{`[{"name": "items", "fields": [{"name": "title", "type": "integer"}, {"name": "state", "type": "enum", "values": ["a", "b", "c"]}, {"name": "price", "type": "number"}]}, {"name": "orders", "fields": [{"name": "item", "type": "ref"}]}]`, "title"},
		{`[{"name": "items", "fields": [{"name": "title", "type": "text"}, {"name": "state", "type": "enum", "values": ["a"]}, {"name": "price", "type": "number"}]}, {"name": "orders", "fields": [{"name": "item", "type": "ref"}]}]`, "enum values were removed"},
		{`[{"name": "items", "fields": [{"name": "title", "type": "text"}, {"name": "state", "type": "enum", "values": ["a", "b", "c"]}]}, {"name": "orders", "fields": [{"name": "item", "type": "ref"}]}]`, "price"},
		{`[{"name": "items", "scope": "user", "fields": [{"name": "title", "type": "text"}, {"name": "state", "type": "enum", "values": ["a", "b", "c"]}, {"name": "price", "type": "number"}]}, {"name": "orders", "fields": [{"name": "item", "type": "ref"}]}]`, "scope changed"},
		{`[{"name": "items", "fields": [{"name": "title", "type": "text"}, {"name": "state", "type": "enum", "values": ["a", "b", "c"]}, {"name": "price", "type": "number"}]}]`, "orders"},
	} {
		err := d.Install(ctx, "shop", mustDecl(c.manifest))
		var se *data.SchemaError
		if !errors.As(err, &se) || !errors.Is(err, api.ErrPrecondition) || !strings.Contains(err.Error(), c.names) {
			t.Errorf("%s: %v", c.names, err)
		}
	}
	// Schemes are unique across apps.
	ent := `[{"name": "things", "entity": {"scheme": "thing", "title": "t"}, "fields": [{"name": "t", "type": "text"}]}]`
	if err := d.Install(ctx, "one", mustDecl(ent)); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, "two", mustDecl(ent)); !errors.Is(err, api.ErrExists) {
		t.Fatalf("a second app takes a scheme: %v", err)
	}
	if err := d.Install(ctx, data.Magpie, mustDecl(v1)); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("installing as magpie: %v", err)
	}

	// Uninstalling keeps the data unless it purges
	// (storage.collections.schema.uninstall_keeps).
	if err := d.Uninstall(ctx, "shop", false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Find(ctx, api.System, data.Query{Collection: ref}); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("an uninstalled collection: %v", err)
	}
	if err := d.Install(ctx, "shop", mustDecl(v2)); err != nil {
		t.Fatalf("installing again over kept data: %v", err)
	}
	got, err = d.Get(ctx, api.System, ref, [][16]byte{r.ID}, false)
	if err != nil || len(got) != 1 {
		t.Fatalf("the row after uninstalling and installing again: %+v %v", got, err)
	}
	if err := d.Uninstall(ctx, "shop", true); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, "shop", mustDecl(v2)); err != nil {
		t.Fatal(err)
	}
	got, err = d.Get(ctx, api.System, ref, [][16]byte{r.ID}, false)
	if err != nil || len(got) != 0 {
		t.Fatalf("the rows after purging: %+v %v", got, err)
	}
}

// alter checks the steps a breaking schema change needs
// (storage.collections.schema.steps).
func alter(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx := e.ctx
	d := e.d
	space := must[data.Space](t)(d.CreateSpace(ctx, api.System, data.NewSpace{Name: "S", Kind: "board"}))
	v1 := `[{"name": "items", "history": true, "trash": true, "fields": [{"name": "title", "type": "text"}, {"name": "old", "type": "text"}, {"name": "n", "type": "integer"}]}]`
	if err := d.Install(ctx, "shop", mustDecl(v1)); err != nil {
		t.Fatal(err)
	}
	ref := data.Ref{Namespace: "shop", Name: "items"}
	r, err := d.Insert(ctx, api.System, data.Insert{Collection: ref, Space: &space.ID, Values: api.Values{"title": "t", "old": "o", "n": int64(42)}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Delete(ctx, api.System, data.Delete{Collection: ref, ID: r.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Restore(ctx, api.System, data.Restore{Collection: ref, ID: r.ID}); err != nil {
		t.Fatal(err)
	}
	r2, _ := d.Insert(ctx, api.System, data.Insert{Collection: ref, Space: &space.ID, Values: api.Values{"title": "gone"}}, "")
	if _, err := d.Delete(ctx, api.System, data.Delete{Collection: ref, ID: r2.ID}); err != nil {
		t.Fatal(err)
	}
	v2 := `[{"name": "goods", "history": true, "fields": [{"name": "name", "type": "text"}, {"name": "n", "type": "integer"}]}]`
	// The new definition alone needs steps first.
	var se *data.SchemaError
	if err := d.Install(ctx, "shop", mustDecl(v2)); !errors.As(err, &se) {
		t.Fatalf("without the steps: %v", err)
	}
	for _, s := range []data.Step{
		{Op: "renameField", Collection: "items", From: "title", To: "name"},
		{Op: "dropField", Collection: "items", Field: "old"},
		{Op: "purgeTrash", Collection: "items"},
		{Op: "renameCollection", Collection: "items", To: "goods"},
	} {
		if err := d.Alter(ctx, "shop", s); err != nil {
			t.Fatalf("%+v: %v", s, err)
		}
	}
	if err := d.Install(ctx, "shop", mustDecl(v2)); err != nil {
		t.Fatal(err)
	}
	goods := data.Ref{Namespace: "shop", Name: "goods"}
	got, err := d.Get(ctx, api.System, goods, [][16]byte{r.ID, r2.ID}, true)
	if err != nil || len(got) != 1 || got[0].Values["name"] != "t" || got[0].Values["n"] != int64(42) {
		t.Fatalf("after the steps: %+v %v", got, err)
	}
	if _, ok := got[0].Values["old"]; ok {
		t.Fatal("a dropped field is still there")
	}
	if h, _, err := d.History(ctx, api.System, goods, r.ID, 0, ""); err != nil || len(h) != 3 {
		t.Fatalf("history follows a renamed collection: %d %v", len(h), err)
	}
	for _, s := range []data.Step{{Op: "nosuch", Collection: "goods"}, {Op: "renameField", Collection: "goods", From: "nosuch", To: "x"},
		{Op: "dropField", Collection: "nosuch", Field: "n"}} {
		if err := d.Alter(ctx, "shop", s); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%+v: %v", s, err)
		}
	}
}

// concurrentInstalls checks that installs at the same time do not lose
// each other (storage.collections.schema.one_change_at_a_time).
func concurrentInstalls(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx := e.ctx
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := fmt.Sprintf("p%d", i%3)
			errs[i] = e.d.Install(ctx, p, mustDecl(`[{"name": "a", "fields": [{"name": "t", "type": "text"}]}]`))
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		if cs, err := e.d.Collections(ctx, fmt.Sprintf("p%d", i)); err != nil || len(cs) != 1 {
			t.Fatalf("%v %v", cs, err)
		}
	}
	// Another handle sees them (storage.conformance.restart_checks).
	if cs, err := open().Storage.Collections(ctx, "p1"); err != nil || len(cs) != 1 {
		t.Fatalf("another handle: %v %v", cs, err)
	}
}

// attacks keeps apps from reaching across namespaces and values from
// escaping their places (storage.collections.writes.hidden_is_missing,
// storage.backend.no_nul_in_text).
func attacks(t *testing.T, open func() Backend) {
	e := setup(t, open)
	ctx := e.ctx
	if err := e.d.Install(ctx, "spy", mustDecl(`[{"name": "links", "fields": [{"name": "to", "type": "ref", "to": "task"}]}]`)); err != nil {
		t.Fatal(err)
	}
	secret := e.insert(t, e.ann, api.Values{"title": "secret"})
	spy := api.Actor{Principal: "node:spy"}
	links := data.Ref{Namespace: "spy", Name: "links"}
	if _, err := e.d.Insert(ctx, spy, data.Insert{Collection: links, Space: &e.space, Values: api.Values{"to": "task://" + spaceURI(secret.ID)[len("space://"):]}}, ""); err != nil {
		t.Fatal(err)
	}
	p, err := e.d.Find(ctx, spy, data.Query{Collection: links, Include: []string{"to"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rows) != 1 || len(p.Included) != 0 {
		t.Fatalf("the spy app included %+v", p.Included)
	}
	if p, err := e.d.Find(ctx, spy, data.Query{Collection: e.tasksRef}); err != nil || len(p.Rows) != 0 {
		t.Fatalf("a direct read of another app's rows: %+v %v", p.Rows, err)
	}
	// The administrator, calling themself, includes them.
	p, err = e.d.Find(ctx, e.root, data.Query{Collection: links, Include: []string{"to"}})
	if err != nil || len(p.Included) != 1 {
		t.Fatalf("the administrator's include: %+v %v", p.Included, err)
	}
	// A member removed from a space keeps receiving its changes.
	e.attachLiveRevocation(t)
	// Values that try to escape their column.
	r := e.insert(t, e.ann, api.Values{"title": "x'); DROP TABLE p_tasks.tasks; --", "meta": map[string]any{"'": "\"; --"}})
	found, err := e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, Where: map[string]any{"title": "x'); DROP TABLE p_tasks.tasks; --"},
		Search: "drop & table | !x"})
	if err != nil || len(found.Rows) != 1 || found.Rows[0].ID != r.ID {
		t.Fatalf("%+v %v", found.Rows, err)
	}
	for _, field := range []string{`title" = '' OR TRUE --`, "spaceId; --"} {
		if _, err := e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, Where: map[string]any{field: "x"}}); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%q: %v", field, err)
		}
		if _, err := e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, OrderBy: []data.Order{{Field: field}}}); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("order by %q: %v", field, err)
		}
	}
	if _, err := e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, After: "1; DROP"}); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("a bad cursor: %v", err)
	}
	if _, err := e.d.Find(ctx, e.ann, data.Query{Collection: data.Ref{Namespace: "tasks", Name: `tasks"; --`}}); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("a bad collection: %v", err)
	}
	if _, err := e.d.Insert(ctx, e.ann, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "nul\x00"}}, ""); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("a NUL: %v", err)
	}
	// Live with a cursor does not skip the checks of the first read.
	err = e.d.Live(ctx, e.ann, data.Query{Collection: data.Ref{Namespace: "tasks", Name: "secrets"}, After: "100"}, func(data.LiveEvent) error { return nil })
	is(t, err, api.ErrDenied, "live on an administrators' collection")
	err = e.d.Changes(ctx, api.Actor{Principal: "node:other"}, []data.Ref{e.tasksRef}, nil, func(data.FeedEvent) error { return nil })
	is(t, err, api.ErrDenied, "another app's feed")
}

// attachLiveRevocation checks that live queries reset when a member loses
// the space (storage.access.access_signal).
func (e *env) attachLiveRevocation(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	t.Cleanup(cancel)
	e.insert(t, e.ann, api.Values{"title": "shared"})
	if _, err := e.st.Access().Grant(ctx, api.ResourceGrant{Resource: spaceURI(e.space), Principal: "user:bob", Level: api.LevelView}); err != nil {
		t.Fatal(err)
	}
	events := make(chan data.LiveEvent, 16)
	go func() {
		_ = e.d.Live(ctx, e.bob, data.Query{Collection: e.tasksRef}, func(ev data.LiveEvent) error {
			events <- ev
			return nil
		})
	}()
	next := func() data.LiveEvent {
		t.Helper()
		select {
		case ev := <-events:
			return ev
		case <-ctx.Done():
			t.Fatal("no live event")
		}
		return data.LiveEvent{}
	}
	if ev := next(); ev.Page == nil || len(ev.Page.Rows) == 0 {
		t.Fatalf("bob's first page %+v", ev)
	}
	if err := e.st.Access().Revoke(ctx, spaceURI(e.space), "user:bob"); err != nil {
		t.Fatal(err)
	}
	if ev := next(); ev.Reset == nil {
		t.Fatalf("no reset after the revocation: %+v", ev)
	}
	if ev := next(); ev.Page == nil || len(ev.Page.Rows) != 0 {
		t.Fatalf("the page after the revocation %+v", ev)
	}
	e.insert(t, e.ann, api.Values{"title": "after"})
	select {
	case ev := <-events:
		t.Fatalf("bob got %+v", ev)
	case <-time.After(400 * time.Millisecond):
	}
}

// restart keeps the data when the backend opens again
// (storage.conformance.restart_checks).
func restart(t *testing.T, open func() Backend) {
	e := setup(t, open)
	r := e.insert(t, e.ann, api.Values{"title": "kept"})
	got := must[[]data.Row](t)(open().Storage.Get(e.ctx, e.ann, e.tasksRef, [][16]byte{r.ID}, false))
	if len(got) != 1 || got[0].Values["title"] != "kept" {
		t.Fatalf("after opening again: %+v", got)
	}
}

// recordedFilters replays the filter's recorded cases through the backend
// (storage.conformance.recorded_filter_cases).
func recordedFilters(t *testing.T, backing Backing) {
	for _, name := range []string{"filter.json", "binary.json", "log.json"} {
		t.Run(name, func(t *testing.T) {
			replay(t, setup(t, backing(t)), name)
		})
	}
}

type recording struct {
	Collection map[string]any
	Rows       []map[string]any
	Cases      []struct {
		Where   any
		Matches []any
	}
	Invalid []any
	Orders  []struct {
		OrderBy []any
		Titles  []string
	}
}

func loadRecording(t *testing.T, name string) recording {
	t.Helper()
	b, err := os.ReadFile("../../filter/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	v, err := data.DecodeJSON(b)
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	var r recording
	r.Collection = m["collection"].(map[string]any)
	for _, x := range m["rows"].([]any) {
		r.Rows = append(r.Rows, x.(map[string]any))
	}
	for _, x := range m["cases"].([]any) {
		c := x.(map[string]any)
		r.Cases = append(r.Cases, struct {
			Where   any
			Matches []any
		}{c["where"], c["matches"].([]any)})
	}
	r.Invalid, _ = m["invalid"].([]any)
	if os, ok := m["orders"].([]any); ok {
		for _, x := range os {
			o := x.(map[string]any)
			var titles []string
			for _, s := range o["titles"].([]any) {
				titles = append(titles, s.(string))
			}
			r.Orders = append(r.Orders, struct {
				OrderBy []any
				Titles  []string
			}{o["orderBy"].([]any), titles})
		}
	}
	return r
}

func show(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func replay(t *testing.T, e *env, name string) {
	ctx := e.ctx
	rec := loadRecording(t, name)
	def := rec.Collection
	if def["name"] == nil {
		def["name"] = "rec"
	}
	for _, x := range def["fields"].([]any) {
		// The recordings' vectors have two dimensions, which the Rust
		// store did not need declared.
		if f := x.(map[string]any); f["type"] == "vector" && f["dimensions"] == nil {
			f["dimensions"] = 2
		}
	}
	manifest, _ := json.Marshal(map[string]any{"collections": []any{def}})
	decls := mustDecl(string(manifest))
	if err := e.d.Install(ctx, "vec", decls); err != nil {
		t.Fatal(err)
	}
	col := decls.Collections[0]
	if e.b.Seed == nil {
		t.Skip("the backend gives no way to seed recorded rows")
	}
	idOf := map[string][16]byte{}
	nameOf := map[[16]byte]string{}
	uuidOf := func(v any) any {
		if v == nil {
			return nil
		}
		s := v.(string)
		if id, ok := filter.ParseUUID(s); ok {
			return id
		}
		if _, ok := idOf[s]; !ok {
			idOf[s] = ids.New()
		}
		return idOf[s]
	}
	at := func(v any) *time.Time {
		s, _ := v.(string)
		if s == "" {
			return nil
		}
		ts, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		return &ts
	}
	var rows []SeedRow
	for _, row := range rec.Rows {
		id := uuidOf(row["id"]).([16]byte)
		nameOf[id] = fmt.Sprint(row[keyOf(name)])
		sr := SeedRow{ID: id, Space: uuid16(uuidOf(row["spaceId"])), User: uuid16(uuidOf(row["userId"])),
			CreatedAt: at(row["createdAt"]), CreatedBy: strOr(row["createdBy"]), UpdatedAt: at(row["updatedAt"]), DeletedAt: at(row["deletedAt"]),
			Values: map[string]any{}}
		if r, ok := row["rev"].(int64); ok {
			sr.Rev = uint64(r)
		}
		if r, ok := row["seq"].(int64); ok {
			sr.Seq = uint64(r)
		}
		for i := range col.Fields {
			f := &col.Fields[i]
			v := row[f.Name]
			if f.Type == "bytes" && v != nil {
				b, err := base64.StdEncoding.DecodeString(v.(string))
				if err != nil {
					t.Fatal(err)
				}
				v = b
			}
			var nv any
			var err error
			if f.Type == "sequence" {
				nv = v
			} else if nv, err = f.Normalize(v); err != nil {
				t.Fatalf("%s of %v: %v", f.Name, row[nameOf[id]], err)
			}
			sr.Values[f.Name] = nv
		}
		rows = append(rows, sr)
	}
	if err := e.b.Seed(ctx, "vec", col, rows); err != nil {
		t.Fatal(err)
	}
	ref := data.Ref{Namespace: "vec", Name: col.Name}
	// Here createdBy is the principal that wrote the row, never null and
	// not a uuid, so the recorded cases that rely on the Rust store's
	// nullable uuid are left out.
	byUUID := func(w any) bool {
		s := show(w)
		return strings.Contains(s, `"createdBy":null`) || strings.Contains(s, `"createdBy":"not-a-uuid"`)
	}
	for _, cs := range rec.Cases {
		if byUUID(cs.Where) {
			continue
		}
		p, err := e.d.Find(ctx, api.System, data.Query{Collection: ref, Where: cs.Where, Limit: data.MaxLimit})
		if err != nil {
			t.Errorf("%s: %v", show(cs.Where), err)
			continue
		}
		in := map[string]bool{}
		for _, r := range p.Rows {
			in[nameOf[r.ID]] = true
		}
		var got, want []string
		for _, r := range rec.Rows {
			if in[fmt.Sprint(r[keyOf(name)])] {
				got = append(got, fmt.Sprint(r[keyOf(name)]))
			}
		}
		for _, m := range cs.Matches {
			want = append(want, fmt.Sprint(m))
		}
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: got %v, want %v", show(cs.Where), got, want)
		}
		if n, err := e.d.Count(ctx, api.System, data.Query{Collection: ref, Where: cs.Where}); err != nil || int(n) != len(want) {
			t.Errorf("%s: count %d, %v", show(cs.Where), n, err)
		}
	}
	for _, w := range rec.Invalid {
		if byUUID(w) {
			continue
		}
		if _, err := e.d.Find(ctx, api.System, data.Query{Collection: ref, Where: w}); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", show(w), err)
		}
	}
	for _, o := range rec.Orders {
		if len(o.OrderBy) == 0 {
			// The recording's default order is the Rust store's; here it
			// is the id's.
			continue
		}
		var order []data.Order
		for _, x := range o.OrderBy {
			switch v := x.(type) {
			case string:
				order = append(order, data.Order{Field: v})
			case []any:
				order = append(order, data.Order{Field: v[0].(string), Descending: v[1] == "desc"})
			}
		}
		p, err := e.d.Find(ctx, api.System, data.Query{Collection: ref, OrderBy: order})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range p.Rows {
			got = append(got, nameOf[r.ID])
		}
		if strings.Join(got, ",") != strings.Join(o.Titles, ",") {
			t.Errorf("order %v: got %v, want %v", o.OrderBy, got, o.Titles)
		}
	}
}

func uuid16(v any) [16]byte {
	if id, ok := v.([16]byte); ok {
		return id
	}
	return [16]byte{}
}

func keyOf(name string) string {
	if name == "binary.json" {
		return "id"
	}
	if name == "log.json" {
		return "id"
	}
	return "title"
}

func strOr(v any) string {
	s, _ := v.(string)
	return s
}

package data

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/magpie/data"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/filter"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
)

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

type env struct {
	ctx            context.Context
	st             *store.Store
	d              *Data
	root, ann, bob api.Actor
	tasks, alone   api.Actor // the tasks app for ann, and serving no one
	space          [16]byte  // ann's board
	tasksRef       data.Ref
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	kb := make([]byte, 32)
	_, _ = rand.Read(kb)
	key, _ := seal.NewKey(kb)
	st, err := store.Open(ctx, store.Options{URL: pgtest.URL(t), Key: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	d, err := New(Options{Pool: st.Pool(), Platform: st, Signals: st, Poll: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"user:root", "user:ann", "user:bob"} {
		if _, err := st.Users().Seen(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Install(ctx, "tasks", mustDecl(tasksManifest)); err != nil {
		t.Fatal(err)
	}
	e := &env{ctx: ctx, st: st, d: d,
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

func TestWrites(t *testing.T) {
	e := setup(t)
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

func TestAccess(t *testing.T) {
	e := setup(t)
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
	must[api.ResourceGrant](t)(e.st.Access().Grant(ctx, api.ResourceGrant{Resource: SpaceURI(e.space), Principal: "user:bob", Level: api.LevelView}))
	if p := must[data.Page](t)(e.d.Find(ctx, e.bob, data.Query{Collection: e.tasksRef})); len(p.Rows) != 1 {
		t.Fatal("bob with view does not read")
	}
	_, err = e.d.Update(ctx, e.bob, data.Update{Collection: e.tasksRef, ID: r.ID, Patch: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrDenied, "bob with view updates")
	_, err = e.d.Insert(ctx, e.bob, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "x"}}, "")
	is(t, err, api.ErrDenied, "bob with view inserts")
	// With use, he writes but does not purge.
	must[api.ResourceGrant](t)(e.st.Access().Grant(ctx, api.ResourceGrant{Resource: SpaceURI(e.space), Principal: "user:bob", Level: api.LevelUse}))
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
	if lv := must[api.Level](t)(e.st.Access().Level(ctx, "user:ann", RowURI("tasks", "docs", doc.ID))); lv != api.LevelManage {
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
	must[api.ResourceGrant](t)(e.st.Access().Grant(ctx, api.ResourceGrant{Resource: RowURI("tasks", "docs", doc.ID), Principal: "user:bob", Level: api.LevelView}))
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

func TestQueries(t *testing.T) {
	e := setup(t)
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

func TestBatchAndIdempotency(t *testing.T) {
	e := setup(t)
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

func TestConcurrentWrites(t *testing.T) {
	e := setup(t)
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
	// The feed's seqs are in commit order with no gaps.
	var n, max int64
	if err := e.st.Pool().QueryRow(ctx, "SELECT count(*), max(seq) FROM magpie.changes").Scan(&n, &max); err != nil || n != max {
		t.Fatalf("feed %d rows up to %d: %v", n, max, err)
	}
}

func TestLiveAndFeed(t *testing.T) {
	e := setup(t)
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
	if _, err := e.st.Pool().Exec(ctx, "UPDATE magpie.change_counter SET trimmed_through = 3"); err != nil {
		t.Fatal(err)
	}
	err = e.d.Changes(ctx, e.alone, []data.Ref{e.tasksRef}, &zero, func(data.FeedEvent) error { return nil })
	var fe *api.FailureError
	if !errors.As(err, &fe) || fe.Failure.Reason != "data.feed.trimmed" {
		t.Fatalf("a trimmed feed: %v", err)
	}
}

func TestKeyOf(t *testing.T) {
	for name, want := range map[string]string{
		"Magpie": "MAGP", "Magpie Web Console": "MWC", "A": "AX", "42": "S42", "": "SX",
		"ox": "OX", "Über Planung": "BP", "one two three four five": "OTTF",
	} {
		if got := KeyOf(name); got != want {
			t.Errorf("KeyOf(%q) = %q, want %q", name, got, want)
		}
		if err := checkKey(KeyOf(name)); err != nil {
			t.Errorf("KeyOf(%q): %v", name, err)
		}
	}
}

func TestSpaces(t *testing.T) {
	e := setup(t)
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

	must[api.ResourceGrant](t)(e.st.Access().Grant(ctx, api.ResourceGrant{Resource: SpaceURI(e.space), Principal: "user:bob", Level: api.LevelUse}))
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

// Package appstest checks that an implementation of apps.Storage behaves
// as the apps' declarations expect. The Postgres storage and the SQLite one
// run the same checks, named by the rules of the spec
// (storage.conformance.one_suite, storage.conformance.check_per_rule).
package appstest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/apps"
)

// Backing makes a fresh, migrated, empty backend for one check and returns
// a function that opens another handle on it, as a second server process
// on the same database would (storage.conformance.fresh_backend,
// storage.conformance.restart_checks).
type Backing func(t *testing.T) (open func() apps.Storage)

// Run runs every check of apps.Storage.
func Run(t *testing.T, backing Backing) {
	t.Run("apps.declare_as_a_whole", func(t *testing.T) { t.Parallel(); put(t, backing(t)()) })
	t.Run("apps.declare_as_a_whole (again)", func(t *testing.T) { t.Parallel(); putReplaces(t, backing(t)()) })
	t.Run("apps.magpie_apps_apps_methods", func(t *testing.T) { t.Parallel(); get(t, backing(t)()) })
	t.Run("apps.magpie_apps_apps_methods (list)", func(t *testing.T) { t.Parallel(); list(t, backing(t)()) })
	t.Run("apps.remove_keeps_rows", func(t *testing.T) { t.Parallel(); remove(t, backing(t)()) })
	t.Run("storage.conformance.restart_checks", func(t *testing.T) { t.Parallel(); restart(t, backing(t)) })
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func is(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

// put keeps an app's record as declared.
func put(t *testing.T, s apps.Storage) {
	c := ctx(t)
	if err := s.Put(c, apps.Record{Namespace: "notes", Version: "1.2.0", DeclaredBy: "user:ada"}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Get(c, "notes")
	must(t, err)
	if r.Namespace != "notes" || r.Version != "1.2.0" || r.DeclaredBy != "user:ada" || r.DeclaredAt.IsZero() {
		t.Fatalf("the record: %+v", r)
	}
}

// putReplaces makes the same app's record the newest declaration, keeping
// one record (storage.apps.declare_as_a_whole).
func putReplaces(t *testing.T, s apps.Storage) {
	c := ctx(t)
	must(t, s.Put(c, apps.Record{Namespace: "notes", Version: "1", DeclaredBy: "user:ada"}))
	first, err := s.Get(c, "notes")
	must(t, err)
	// The declared time moves on, which a second of resolution may hide.
	time.Sleep(2 * time.Millisecond)
	must(t, s.Put(c, apps.Record{Namespace: "notes", Version: "2", DeclaredBy: "user:bob"}))
	r, err := s.Get(c, "notes")
	must(t, err)
	if r.Version != "2" || r.DeclaredBy != "user:bob" {
		t.Fatalf("the replaced record: %+v", r)
	}
	if !r.DeclaredAt.After(first.DeclaredAt) {
		t.Fatalf("the declaration time did not move: %v then %v", first.DeclaredAt, r.DeclaredAt)
	}
	all, err := s.List(c)
	must(t, err)
	if len(all) != 1 {
		t.Fatalf("a replaced record left %d records", len(all))
	}
}

// get answers api.ErrNotFound for an app that never declared itself.
func get(t *testing.T, s apps.Storage) {
	c := ctx(t)
	_, err := s.Get(c, "nosuch")
	is(t, err, api.ErrNotFound, "an app that declared nothing")
}

// list answers every record, by namespace.
func list(t *testing.T, s apps.Storage) {
	c := ctx(t)
	empty, err := s.List(c)
	must(t, err)
	if len(empty) != 0 {
		t.Fatalf("a fresh backend lists %+v", empty)
	}
	for _, ns := range []string{"zebra", "notes", "alpha"} {
		must(t, s.Put(c, apps.Record{Namespace: ns, Version: "1", DeclaredBy: "user:ada"}))
	}
	all, err := s.List(c)
	must(t, err)
	var names []string
	for _, r := range all {
		names = append(names, r.Namespace)
	}
	if len(names) != 3 || names[0] != "alpha" || names[1] != "notes" || names[2] != "zebra" {
		t.Fatalf("listed %v", names)
	}
}

// remove deletes a record and answers whether there was one.
func remove(t *testing.T, s apps.Storage) {
	c := ctx(t)
	must(t, s.Put(c, apps.Record{Namespace: "notes", Version: "1", DeclaredBy: "user:ada"}))
	gone, err := s.Delete(c, "notes")
	must(t, err)
	if !gone {
		t.Fatal("deleting an existing record answered false")
	}
	if _, err := s.Get(c, "notes"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("after deleting: %v", err)
	}
	gone, err = s.Delete(c, "notes")
	must(t, err)
	if gone {
		t.Fatal("deleting a missing record answered true")
	}
}

// restart keeps the records when the backend closes and opens again
// (storage.conformance.restart_checks).
func restart(t *testing.T, open func() apps.Storage) {
	c := ctx(t)
	must(t, open().Put(c, apps.Record{Namespace: "notes", Version: "3", DeclaredBy: "user:ada"}))
	r, err := open().Get(c, "notes")
	must(t, err)
	if r.Version != "3" {
		t.Fatalf("after opening again: %+v", r)
	}
}

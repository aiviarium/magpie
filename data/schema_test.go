package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/aiviarium/rookery/platform/api"
)

// manifestOf reads collections as JSON, unchecked: Install checks them.
func manifestOf(collections string) Declarations {
	var cols []CollectionDef
	if err := json.Unmarshal([]byte(collections), &cols); err != nil {
		panic(err)
	}
	return Declarations{Collections: cols}
}

func TestDefinitionsAreValidated(t *testing.T) {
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
	}
	for _, b := range bad {
		if _, err := ParseCollections([]byte(b)); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", b, err)
		}
	}
	if err := ValidPlugin("Bad"); err == nil {
		t.Error("a bad plugin id")
	}
}

func TestSchemaChanges(t *testing.T) {
	ctx, st, d := openData(t)
	v1 := `[{"name": "items", "fields": [{"name": "title", "type": "text"}, {"name": "state", "type": "enum", "values": ["a", "b"]}]}]`
	if err := d.Install(ctx, "shop", manifestOf(v1), InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, "shop", manifestOf(v1), InstallOptions{}); err != nil {
		t.Fatalf("installing again: %v", err)
	}
	space := [16]byte{1}
	if _, err := st.Pool().Exec(ctx, "INSERT INTO rookery.spaces (id, slug, name, kind, owner) VALUES ($1, 's', 'S', 'x', 'user:a')", space); err != nil {
		t.Fatal(err)
	}
	ref := Ref{"shop", "items"}
	r, err := d.Insert(ctx, api.System, Insert{Collection: ref, Space: &space, Values: api.Values{"title": "kept", "state": "a"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	// Additive: a field, an enum value, an index, a new collection.
	v2 := `[{"name": "items", "indexes": [["title"]], "fields": [{"name": "title", "type": "text", "search": true},
		{"name": "state", "type": "enum", "values": ["a", "b", "c"]}, {"name": "price", "type": "number"}]},
		{"name": "orders", "fields": [{"name": "item", "type": "ref"}]}]`
	if err := d.Install(ctx, "shop", manifestOf(v2), InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := d.Get(ctx, api.System, ref, [][16]byte{r.ID}, false)
	if err != nil || len(got) != 1 || got[0].Values["title"] != "kept" || got[0].Values["price"] != nil {
		t.Fatalf("the row after an additive change: %+v %v", got, err)
	}
	if p, err := d.Find(ctx, api.System, Query{Collection: ref, Search: "kept"}); err != nil || len(p.Rows) != 1 {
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
		err := d.Install(ctx, "shop", manifestOf(c.manifest), InstallOptions{})
		var se *SchemaError
		if !errors.As(err, &se) || !errors.Is(err, api.ErrPrecondition) || !strings.Contains(err.Error(), c.names) {
			t.Errorf("%s: %v", c.names, err)
		}
	}
	// Schemes are unique across plugins.
	ent := `[{"name": "things", "entity": {"scheme": "thing", "title": "t"}, "fields": [{"name": "t", "type": "text"}]}]`
	if err := d.Install(ctx, "one", manifestOf(ent), InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, "two", manifestOf(ent), InstallOptions{}); !errors.Is(err, api.ErrExists) {
		t.Fatalf("a second plugin takes a scheme: %v", err)
	}
	if err := d.Install(ctx, Rookery, manifestOf(v1), InstallOptions{}); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("installing as rookery: %v", err)
	}

	// Uninstalling keeps the data unless it purges.
	if err := d.Uninstall(ctx, "shop", false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Collection(ctx, "shop", "items"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("an uninstalled collection: %v", err)
	}
	var n int
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM p_shop.items").Scan(&n); err != nil || n != 1 {
		t.Fatalf("the data after uninstalling: %d %v", n, err)
	}
	if err := d.Install(ctx, "shop", manifestOf(v2), InstallOptions{}); err != nil {
		t.Fatalf("installing again over kept data: %v", err)
	}
	if err := d.Uninstall(ctx, "shop", true); err != nil {
		t.Fatal(err)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM information_schema.schemata WHERE schema_name = 'p_shop'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("the schema after purging: %d %v", n, err)
	}
}

func TestMigrations(t *testing.T) {
	ctx, st, d := openData(t)
	space := [16]byte{1}
	if _, err := st.Pool().Exec(ctx, "INSERT INTO rookery.spaces (id, slug, name, kind, owner) VALUES ($1, 's', 'S', 'x', 'user:a')", space); err != nil {
		t.Fatal(err)
	}
	v1 := `[{"name": "items", "history": true, "trash": true, "fields": [{"name": "title", "type": "text"}, {"name": "old", "type": "text"}, {"name": "n", "type": "text"}]}]`
	var ran []string
	opts := func(ms ...Migration) InstallOptions {
		return InstallOptions{Migrations: ms, Transform: func(_ context.Context, plugin, step string) error {
			ran = append(ran, plugin+"/"+step)
			return nil
		}}
	}
	if err := d.Install(ctx, "shop", manifestOf(v1), opts()); err != nil {
		t.Fatal(err)
	}
	ref := Ref{"shop", "items"}
	r, err := d.Insert(ctx, api.System, Insert{Collection: ref, Space: &space, Values: api.Values{"title": "t", "old": "o", "n": "42"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Delete(ctx, api.System, Delete{Collection: ref, ID: r.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Restore(ctx, api.System, Restore{Collection: ref, ID: r.ID}); err != nil {
		t.Fatal(err)
	}
	r2, _ := d.Insert(ctx, api.System, Insert{Collection: ref, Space: &space, Values: api.Values{"title": "gone"}}, "")
	if _, err := d.Delete(ctx, api.System, Delete{Collection: ref, ID: r2.ID}); err != nil {
		t.Fatal(err)
	}
	m1 := Migration{File: "0001.json", Body: []byte(`{"version": 1, "steps": [
		{"op": "renameField", "collection": "items", "from": "title", "to": "name"},
		{"op": "transform", "name": "fill"},
		{"op": "dropField", "collection": "items", "field": "old"},
		{"op": "changeType", "collection": "items", "field": {"name": "n", "type": "integer"}},
		{"op": "purgeTrash", "collection": "items"},
		{"op": "renameCollection", "from": "items", "to": "goods"}]}`)}
	v2 := `[{"name": "goods", "history": true, "fields": [{"name": "name", "type": "text"}, {"name": "n", "type": "integer"}]}]`
	if err := d.Install(ctx, "shop", manifestOf(v2), opts(m1)); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ran) != "[shop/fill]" {
		t.Fatalf("transforms %v", ran)
	}
	goods := Ref{"shop", "goods"}
	got, err := d.Get(ctx, api.System, goods, [][16]byte{r.ID, r2.ID}, true)
	if err != nil || len(got) != 1 || got[0].Values["name"] != "t" || got[0].Values["n"] != int64(42) {
		t.Fatalf("after the migration: %+v %v", got, err)
	}
	if _, ok := got[0].Values["old"]; ok {
		t.Fatal("a dropped field is still there")
	}
	if h, _, err := d.History(ctx, api.System, goods, r.ID, 0, ""); err != nil || len(h) != 3 {
		t.Fatalf("history follows a renamed collection: %d %v", len(h), err)
	}
	// It ran once: installing again runs nothing.
	ran = nil
	if err := d.Install(ctx, "shop", manifestOf(v2), opts(m1)); err != nil || len(ran) != 0 {
		t.Fatalf("again: %v %v", ran, err)
	}
	// A failing step leaves the migration to run again.
	m2 := Migration{File: "0002.json", Body: []byte(`{"version": 2, "steps": [{"op": "renameField", "collection": "goods", "from": "nosuch", "to": "x"}]}`)}
	if err := d.Install(ctx, "shop", manifestOf(v2), opts(m1, m2)); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a bad step: %v", err)
	}
	var n int
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM rookery.plugin_migrations WHERE plugin = 'shop' AND version = 2").Scan(&n); err != nil || n != 0 {
		t.Fatalf("a failed migration was recorded: %d %v", n, err)
	}
	// Bad migration files are refused before anything runs.
	for _, body := range []string{`{"version": 3, "steps": [{"op": "nosuch"}]}`, `{"steps": []}`, `{"version": 3, "extra": 1, "steps": []}`} {
		if err := d.Install(ctx, "shop", manifestOf(v2), opts(Migration{File: "x.json", Body: []byte(body)})); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", body, err)
		}
	}

	// A first install records the migrations without running them, but
	// runs the transforms marked onInstall.
	ran = nil
	seed := Migration{File: "0001.json", Body: []byte(`{"version": 1, "onInstall": true, "steps": [{"op": "renameField", "collection": "x", "from": "a", "to": "b"}, {"op": "transform", "name": "seed"}]}`)}
	if err := d.Install(ctx, "fresh", manifestOf(`[{"name": "x", "fields": [{"name": "b", "type": "text"}]}]`), opts(seed)); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ran) != "[fresh/seed]" {
		t.Fatalf("onInstall transforms %v", ran)
	}
	if err := d.Install(ctx, "fresh2", manifestOf(`[{"name": "x", "fields": []}]`), InstallOptions{Migrations: []Migration{seed}}); !errors.Is(err, api.ErrPrecondition) {
		t.Fatalf("a transform with nothing to run it: %v", err)
	}
}

func TestConcurrentInstalls(t *testing.T) {
	ctx, _, d := openData(t)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := fmt.Sprintf("p%d", i%3)
			errs[i] = d.Install(ctx, p, manifestOf(`[{"name": "a", "fields": [{"name": "t", "type": "text"}]}]`), InstallOptions{})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		if _, err := d.Collection(ctx, fmt.Sprintf("p%d", i), "a"); err != nil {
			t.Fatal(err)
		}
	}
	// Another Data on the same database sees them.
	d2, err := New(d.o)
	if err != nil {
		t.Fatal(err)
	}
	if cs, err := d2.Collections(ctx, "p1"); err != nil || len(cs) != 1 {
		t.Fatalf("%v %v", cs, err)
	}
}

func mustDecl(s string) Declarations {
	d, err := ParseDeclarations([]byte(s))
	if err != nil {
		panic(err)
	}
	return d
}

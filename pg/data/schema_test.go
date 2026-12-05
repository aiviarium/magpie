package data

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/aiviarium/magpie/data"

	"github.com/aiviarium/magpie/api"
)

// manifestOf reads collections as JSON, unchecked: Install checks them.
func manifestOf(collections string) data.Declarations {
	var cols []data.CollectionDef
	if err := json.Unmarshal([]byte(collections), &cols); err != nil {
		panic(err)
	}
	return data.Declarations{Collections: cols}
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
		if _, err := data.ParseCollections([]byte(b)); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", b, err)
		}
	}
	if err := data.ValidApp("Bad"); err == nil {
		t.Error("a bad app id")
	}
}

func TestSchemaChanges(t *testing.T) {
	ctx, st, d := openData(t)
	v1 := `[{"name": "items", "fields": [{"name": "title", "type": "text"}, {"name": "state", "type": "enum", "values": ["a", "b"]}]}]`
	if err := d.Install(ctx, "shop", manifestOf(v1)); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, "shop", manifestOf(v1)); err != nil {
		t.Fatalf("installing again: %v", err)
	}
	space := [16]byte{1}
	if _, err := st.Pool().Exec(ctx, "INSERT INTO magpie.spaces (id, slug, name, kind, owner) VALUES ($1, 's', 'S', 'x', 'user:a')", space); err != nil {
		t.Fatal(err)
	}
	ref := data.Ref{Namespace: "shop", Name: "items"}
	r, err := d.Insert(ctx, api.System, data.Insert{Collection: ref, Space: &space, Values: api.Values{"title": "kept", "state": "a"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	// Additive: a field, an enum value, an index, a new collection.
	v2 := `[{"name": "items", "indexes": [["title"]], "fields": [{"name": "title", "type": "text", "search": true},
		{"name": "state", "type": "enum", "values": ["a", "b", "c"]}, {"name": "price", "type": "number"}]},
		{"name": "orders", "fields": [{"name": "item", "type": "ref"}]}]`
	if err := d.Install(ctx, "shop", manifestOf(v2)); err != nil {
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
		err := d.Install(ctx, "shop", manifestOf(c.manifest))
		var se *data.SchemaError
		if !errors.As(err, &se) || !errors.Is(err, api.ErrPrecondition) || !strings.Contains(err.Error(), c.names) {
			t.Errorf("%s: %v", c.names, err)
		}
	}
	// Schemes are unique across apps.
	ent := `[{"name": "things", "entity": {"scheme": "thing", "title": "t"}, "fields": [{"name": "t", "type": "text"}]}]`
	if err := d.Install(ctx, "one", manifestOf(ent)); err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, "two", manifestOf(ent)); !errors.Is(err, api.ErrExists) {
		t.Fatalf("a second app takes a scheme: %v", err)
	}
	if err := d.Install(ctx, data.Magpie, manifestOf(v1)); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("installing as magpie: %v", err)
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
	if err := d.Install(ctx, "shop", manifestOf(v2)); err != nil {
		t.Fatalf("installing again over kept data: %v", err)
	}
	if err := d.Uninstall(ctx, "shop", true); err != nil {
		t.Fatal(err)
	}
	if err := st.Pool().QueryRow(ctx, "SELECT count(*) FROM information_schema.schemata WHERE schema_name = 'p_shop'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("the schema after purging: %d %v", n, err)
	}
}

func TestAlter(t *testing.T) {
	ctx, st, d := openData(t)
	space := [16]byte{1}
	if _, err := st.Pool().Exec(ctx, "INSERT INTO magpie.spaces (id, slug, name, kind, owner) VALUES ($1, 's', 'S', 'x', 'user:a')", space); err != nil {
		t.Fatal(err)
	}
	v1 := `[{"name": "items", "history": true, "trash": true, "fields": [{"name": "title", "type": "text"}, {"name": "old", "type": "text"}, {"name": "n", "type": "integer"}]}]`
	if err := d.Install(ctx, "shop", manifestOf(v1)); err != nil {
		t.Fatal(err)
	}
	ref := data.Ref{Namespace: "shop", Name: "items"}
	r, err := d.Insert(ctx, api.System, data.Insert{Collection: ref, Space: &space, Values: api.Values{"title": "t", "old": "o", "n": int64(42)}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Delete(ctx, api.System, data.Delete{Collection: ref, ID: r.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Restore(ctx, api.System, data.Restore{Collection: ref, ID: r.ID}); err != nil {
		t.Fatal(err)
	}
	r2, _ := d.Insert(ctx, api.System, data.Insert{Collection: ref, Space: &space, Values: api.Values{"title": "gone"}}, "")
	if _, err := d.Delete(ctx, api.System, data.Delete{Collection: ref, ID: r2.ID}); err != nil {
		t.Fatal(err)
	}
	v2 := `[{"name": "goods", "history": true, "fields": [{"name": "name", "type": "text"}, {"name": "n", "type": "integer"}]}]`
	// The new definition alone needs steps first.
	var se *data.SchemaError
	if err := d.Install(ctx, "shop", manifestOf(v2)); !errors.As(err, &se) {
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
	if err := d.Install(ctx, "shop", manifestOf(v2)); err != nil {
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

func TestConcurrentInstalls(t *testing.T) {
	ctx, _, d := openData(t)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := fmt.Sprintf("p%d", i%3)
			errs[i] = d.Install(ctx, p, manifestOf(`[{"name": "a", "fields": [{"name": "t", "type": "text"}]}]`))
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

func mustDecl(s string) data.Declarations {
	d, err := data.ParseDeclarations([]byte(s))
	if err != nil {
		panic(err)
	}
	return d
}

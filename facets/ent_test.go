package facets_test

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/facets"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/store"
)

// newEntEnv serves rookery.entities over a store.
func newEntEnv(t *testing.T) (*env, *store.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	kb := make([]byte, 32)
	_, _ = rand.Read(kb)
	key, _ := seal.NewKey(kb)
	st, err := store.Open(ctx, store.Options{URL: pgtest.URL(t), Key: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	en, err := entities.New(entities.Options{Pool: st.Pool(), Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	d := facets.Deps{Platform: st, Entities: en, Caller: testCaller}
	fs, err := facets.Build(d)
	if err != nil {
		t.Fatal(err)
	}
	srv := node.New(node.Options{ID: "rookery"})
	for _, f := range fs {
		if _, err := srv.Add(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	c, s := mem.Pipe(mem.Options{})
	go func() { _ = srv.Serve(ctx, s, nil) }()
	client := node.New(node.Options{})
	if err := client.Connect(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	e := &env{t: t, ctx: ctx, client: client, types: map[string]*sval.Types{}}
	for _, f := range fs {
		e.types[f.Def.Name] = sval.New(&f.Def)
		switch f.Def.Name {
		case "rookery.entities":
			conform.AssertImplements(t, f, interfaces.Entities)
		}
	}
	e.seen()
	return e, st
}

const (
	notesFor  = "plugin:notes@user:mo@login.example.test"
	notesSelf = "plugin:notes"
	tasksSelf = "plugin:tasks"
)

func TestEntitiesFacet(t *testing.T) {
	e, st := newEntEnv(t)
	ty := e.ty("rookery.entities")
	var space [16]byte
	space[0] = 9
	reg := func(as string, m map[string]any) (any, error) {
		if m["refs"] == nil {
			m["refs"] = []any{}
		}
		if m["private"] == nil {
			m["private"] = false
		}
		return e.call(as, "rookery.entities", "Entities.register", ty.MustStruct("RegisterEntity", m))
	}
	// mo may not use the space yet.
	_, err := reg(notesFor, map[string]any{"uri": "notes.note://1", "title": "Plans", "space": value.UUID(space)})
	wantCode(t, "register in a space mo may not use", err, status.PermissionDenied)
	if _, err := st.Access().Grant(e.ctx, api.ResourceGrant{Resource: facets.SpaceURI(space), Principal: mo, Level: api.LevelUse}); err != nil {
		t.Fatal(err)
	}
	out, err := reg(notesFor, map[string]any{"uri": "notes.note://1", "title": "Garden plans", "space": value.UUID(space),
		"searchText": "tomatoes", "refs": []any{"tasks://7"}})
	if err != nil {
		t.Fatal(err)
	}
	if m := e.fields("rookery.entities", "EntityInfo", out); m["scheme"] != "notes.note" || m["private"] != false {
		t.Fatalf("registered %v", m)
	}
	_, err = reg(notesSelf, map[string]any{"uri": "tasks://7", "title": "x"})
	wantCode(t, "another's scheme", err, status.PermissionDenied)
	if _, err := reg(tasksSelf, map[string]any{"uri": "tasks://7", "title": "Water the garden", "private": true}); err != nil {
		t.Fatal(err)
	}
	e.must(notesSelf, "rookery.entities", "Entities.alias", ty.MustStruct("AliasRequest", map[string]any{"uri": "notes://plans", "target": "notes.note://1"}))

	// mo sees the note (the space, and as owner) but not the private task.
	l := e.must(mo, "rookery.entities", "Entities.resolve", []any{"notes://plans", "tasks://7"}).([]any)
	if len(l) != 1 || e.fields("rookery.entities", "EntityInfo", l[0])["uri"] != "notes.note://1" {
		t.Fatalf("mo resolves %v", l)
	}
	l = e.must(tasksSelf, "rookery.entities", "Entities.resolve", []any{"tasks://7"}).([]any)
	if len(l) != 1 {
		t.Fatalf("tasks resolves its own: %v", l)
	}
	r := e.fields("rookery.entities", "SearchResult", e.must(mo, "rookery.entities", "Entities.search",
		ty.MustStruct("EntitySearch", map[string]any{"text": "garden", "schemes": []any{}, "spaces": []any{}})))
	if hits := r["hits"].([]any); len(hits) != 1 {
		t.Fatalf("mo searches: %v", r)
	}
	r = e.fields("rookery.entities", "SearchResult", e.must(ada, "rookery.entities", "Entities.search",
		ty.MustStruct("EntitySearch", map[string]any{"text": "garden", "schemes": []any{}, "spaces": []any{}})))
	if hits := r["hits"].([]any); len(hits) != 2 {
		t.Fatalf("ada searches: %v", r)
	}
	tr := e.fields("rookery.entities", "TextResult", e.must(mo, "rookery.entities", "Entities.text",
		ty.MustStruct("TextRequest", map[string]any{"uris": []any{"notes.note://1", "tasks://7"}})))
	if len(tr["texts"].([]any)) != 1 || len(tr["missing"].([]any)) != 1 {
		t.Fatalf("text: %v", tr)
	}
	refs := e.must(mo, "rookery.entities", "Entities.references", ty.MustStruct("ReferenceQuery",
		map[string]any{"uri": "notes.note://1", "direction": ty.Enum("Direction.from")})).([]any)
	if len(refs) != 1 {
		t.Fatalf("refs: %v", refs)
	}
	if m := e.fields("rookery.entities", "Reference", refs[0]); m["to"] != "tasks://7" || m["entity"] != nil || m["dangling"] != false {
		t.Fatalf("a ref to what mo may not see: %v", m)
	}
	_, err = e.call(mo, "rookery.entities", "Entities.references", ty.MustStruct("ReferenceQuery",
		map[string]any{"uri": "tasks://7", "direction": ty.Enum("Direction.to")}))
	wantCode(t, "refs of what mo may not see", err, status.NotFound)
	_, err = e.call(tasksSelf, "rookery.entities", "Entities.remove", "notes.note://1")
	wantCode(t, "remove another's", err, status.PermissionDenied)
	e.must(notesSelf, "rookery.entities", "Entities.remove", "notes.note://1")
	e.must(notesSelf, "rookery.entities", "Entities.remove", "notes.note://1")
}

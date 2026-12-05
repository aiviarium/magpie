package entities_test

import (
	"context"
	"crypto/rand"
	"errors"
	pgentities "github.com/aiviarium/magpie/pg/entities"
	"testing"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/entities"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
)

func open(t *testing.T, text entities.TextFunc) (context.Context, *store.Store, *entities.Entities) {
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
	e, err := entities.New(entities.Options{Storage: pgentities.Storage{Pool: st.Pool()}, Platform: st, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return ctx, st, e
}

func uris(es []entities.Entity) []string {
	var out []string
	for _, x := range es {
		out = append(out, x.URI)
	}
	return out
}

func TestEntities(t *testing.T) {
	ctx, st, e := open(t, func(_ context.Context, uri string) (string, bool, error) {
		if uri == "notes.note://long" {
			return "the full text kept elsewhere", true, nil
		}
		return "", false, nil
	})
	var space [16]byte
	space[0] = 7
	notes := entities.Viewer{Namespace: "notes", Principal: "node:notes"}
	ann := entities.Viewer{Principal: "user:ann"}
	bob := entities.Viewer{Principal: "user:bob"}

	if _, err := e.Register(ctx, "notes", entities.Record{URI: "tasks://1", Title: "x"}); !errors.Is(err, api.ErrDenied) {
		t.Fatalf("another scheme: %v", err)
	}
	if _, err := e.Register(ctx, "notes", entities.Record{URI: "Notes://1", Title: "x"}); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a bad scheme: %v", err)
	}
	if _, err := e.Register(ctx, "notes", entities.Record{URI: "notes.note://a", Title: "Garden plans", Subtitle: "spring",
		Space: &space, SearchText: "tomatoes and basil", Refs: []string{"notes.note://b", "tasks://gone"}, Owner: "user:ann"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Register(ctx, "notes", entities.Record{URI: "notes.note://b", Title: "Garage", Space: &space, Refs: []string{"notes.note://a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Register(ctx, "notes", entities.Record{URI: "notes.note://secret", Title: "Garden secret", Space: &space, Private: true, Owner: "user:ann"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Register(ctx, "notes", entities.Record{URI: "notes.note://long", Title: "Long", Parent: "notes.note://a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Register(ctx, "notes", entities.Record{URI: "notes://folder", Title: "Garden folder"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Register(ctx, "notes.note", entities.Record{URI: "notes.note://a", Title: "x"}); !errors.Is(err, api.ErrDenied) {
		t.Fatalf("another's entity: %v", err)
	}
	// Bob may view the space; Ann owns a and the secret.
	if _, err := st.Access().Grant(ctx, api.ResourceGrant{Resource: "space://07000000000000000000000000000000", Principal: "user:bob", Level: api.LevelView}); err != nil {
		t.Fatal(err)
	}

	got, err := e.Resolve(ctx, bob, []string{"notes.note://a", "notes.note://secret", "notes.note://long", "notes://folder", "notes.note://none"})
	if err != nil {
		t.Fatal(err)
	}
	if u := uris(got); len(u) != 2 || u[0] != "notes.note://a" || u[1] != "notes.note://long" {
		t.Fatalf("bob sees %v", u)
	}
	got, _ = e.Resolve(ctx, ann, []string{"notes.note://secret", "notes.note://b"})
	if u := uris(got); len(u) != 1 || u[0] != "notes.note://secret" {
		t.Fatalf("ann sees %v", u)
	}
	got, _ = e.Resolve(ctx, notes, []string{"notes.note://secret", "notes://folder"})
	if len(got) != 2 {
		t.Fatalf("the namespace sees %v", uris(got))
	}

	// Aliases.
	if err := e.Alias(ctx, "notes", "notes.note://alias", "notes.note://a"); err != nil {
		t.Fatal(err)
	}
	if err := e.Alias(ctx, "notes", "notes.note://alias2", "notes.note://none"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("alias to nothing: %v", err)
	}
	if x, err := e.Get(ctx, bob, "notes.note://alias"); err != nil || x.URI != "notes.note://a" || x.Space == nil || *x.Space != space {
		t.Fatalf("alias: %+v %v", x, err)
	}
	if _, err := e.Get(ctx, bob, "notes.note://secret"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("private: %v", err)
	}

	// Search.
	r, err := e.Search(ctx, bob, entities.Search{Text: "gar"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Hits) != 2 || r.Counts["notes.note"] != 2 || r.Counts["notes"] != 0 {
		t.Fatalf("bob searches gar: %+v", r)
	}
	r, _ = e.Search(ctx, notes, entities.Search{Text: "garden", Schemes: []string{"notes.note"}})
	if len(r.Hits) != 2 || r.Counts["notes"] != 1 || r.Counts["notes.note"] != 2 {
		t.Fatalf("notes searches garden: %+v", r)
	}
	r, _ = e.Search(ctx, bob, entities.Search{Text: "basil"})
	if len(r.Hits) != 1 || r.Hits[0].Entity.URI != "notes.note://a" || r.Hits[0].Snippet == "" {
		t.Fatalf("text: %+v", r)
	}
	r, _ = e.Search(ctx, bob, entities.Search{Text: "!!!"})
	if len(r.Hits) != 0 {
		t.Fatalf("no words: %+v", r)
	}
	// Pages.
	var seen []string
	after := ""
	for range 5 {
		r, err := e.Search(ctx, notes, entities.Search{Limit: 2, After: after})
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range r.Hits {
			seen = append(seen, h.Entity.URI)
		}
		if after = r.Next; after == "" {
			break
		}
	}
	if len(seen) != 5 {
		t.Fatalf("pages: %v", seen)
	}

	// Text.
	texts, missing, err := e.Text(ctx, bob, []string{"notes.note://alias", "notes.note://long", "notes.note://secret"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(texts) != 2 || texts[0].URI != "notes.note://alias" || texts[0].Text != "Garden pla" || !texts[0].Truncated ||
		texts[1].Text != "the full t" || len(missing) != 1 || missing[0] != "notes.note://secret" {
		t.Fatalf("text: %+v %v", texts, missing)
	}

	// References: a refers to b and a missing task; b refers to a.
	refs, err := e.References(ctx, bob, "notes.note://a", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 || refs[0].To != "notes.note://b" || refs[0].Entity == nil || refs[0].Dangling || !refs[1].Dangling || refs[1].Entity != nil {
		t.Fatalf("from a: %+v", refs)
	}
	if err := e.SetRefs(ctx, "notes.note://long", "body", []string{"notes.note://alias"}); err != nil {
		t.Fatal(err)
	}
	refs, _ = e.References(ctx, bob, "notes.note://a", true)
	if len(refs) != 2 {
		t.Fatalf("to a: %+v", refs)
	}
	if _, err := e.References(ctx, bob, "notes.note://secret", true); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("refs of a private one: %v", err)
	}

	// Remove: b goes; a's reference to it dangles.
	if ok, err := e.Remove(ctx, "tasks", "notes.note://b"); !errors.Is(err, api.ErrDenied) || ok {
		t.Fatalf("remove another's: %v", err)
	}
	if ok, err := e.Remove(ctx, "notes", "notes.note://b"); err != nil || !ok {
		t.Fatalf("remove: %v %v", ok, err)
	}
	if ok, _ := e.Remove(ctx, "notes", "notes.note://b"); ok {
		t.Fatal("removed twice")
	}
	refs, _ = e.References(ctx, bob, "notes.note://a", false)
	if len(refs) != 2 || !refs[0].Dangling {
		t.Fatalf("dangling: %+v", refs)
	}
	// Making it private hides it from bob.
	if _, err := e.Register(ctx, "notes", entities.Record{URI: "notes.note://a", Title: "Garden plans", Space: &space, Private: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Get(ctx, bob, "notes.note://a"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("made private: %v", err)
	}
}

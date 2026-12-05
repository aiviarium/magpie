package documents_test

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/apitest"
	"github.com/aiviarium/rookery/platform/documents"
	"github.com/aiviarium/rookery/platform/pgtest"
)

func TestTables(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	p := apitest.NewFake().Open()
	d, err := documents.New(documents.Options{Pool: pool, Platform: p})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(ctx, documents.NewDocument{Parent: "nope", CreatedBy: "user:a"}); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a parent that is no URI: %v", err)
	}
	space := "space://0123456789abcdef0123456789abcdef"
	doc, err := d.Create(ctx, documents.NewDocument{Parent: space, Title: " Plan ", CreatedBy: "user:a", Initial: []byte("s0")})
	if err != nil {
		t.Fatal(err)
	}
	if doc.Title != "Plan" || doc.Space == nil || doc.CreatedBy != "user:a" {
		t.Fatalf("%+v", doc)
	}
	// It inherits the space's grants, and its maker owns it.
	if _, err := p.Access().Grant(ctx, api.ResourceGrant{Resource: space, Principal: "user:b", Level: api.LevelView}); err != nil {
		t.Fatal(err)
	}
	for who, want := range map[string]api.Level{"user:a": api.LevelManage, "user:b": api.LevelView, "user:c": api.LevelNone} {
		if l, err := p.Access().Level(ctx, who, doc.URI()); err != nil || l != want {
			t.Fatalf("%s holds %v (%v), want %v", who, l, err, want)
		}
	}

	load := func() (out []string, last uint64) {
		t.Helper()
		err := d.Load(ctx, doc.ID, func(r documents.Row) error {
			out = append(out, string(r.Data))
			last = r.Seq
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out, last
	}
	for _, u := range []string{"u1", "u2", "u3"} {
		if _, err := d.Append(ctx, doc.ID, []byte(u), "user:a"); err != nil {
			t.Fatal(err)
		}
	}
	rows, last := load()
	if len(rows) != 4 || rows[0] != "s0" || rows[3] != "u3" || last != 3 {
		t.Fatalf("%v %d", rows, last)
	}
	if _, err := d.Compact(ctx, doc.ID, []byte("s2"), 9); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("compacting past the last update: %v", err)
	}
	n, err := d.Compact(ctx, doc.ID, []byte("s2"), 2)
	if err != nil || n != 2 {
		t.Fatalf("compact: %d %v", n, err)
	}
	if seq, err := d.Append(ctx, doc.ID, []byte("u4"), "user:a"); err != nil || seq != 4 {
		t.Fatalf("append after compacting: %d %v", seq, err)
	}
	if rows, last = load(); len(rows) != 3 || rows[0] != "s2" || rows[1] != "u3" || last != 4 {
		t.Fatalf("%v %d", rows, last)
	}

	if err := d.SetIndex(ctx, doc.ID, documents.Index{Title: "From content", Text: "From content\nbody", Mentions: []string{"user://x"}}); err != nil {
		t.Fatal(err)
	}
	if ix, err := d.Indexed(ctx, doc.ID); err != nil || ix.Text != "From content\nbody" || len(ix.Mentions) != 1 {
		t.Fatalf("%+v %v", ix, err)
	}
	// A new mention tells the person, once, if they may read it and did
	// not write it.
	uri := func(principal string) string {
		u, err := p.Users().Seen(ctx, principal)
		if err != nil {
			t.Fatal(err)
		}
		return "user://" + hex.EncodeToString(u.ID[:])
	}
	uri("user:first") // the first person seen becomes an administrator
	ma, mb, mc := uri("user:a"), uri("user:b"), uri("user:c")
	for range 2 {
		if err := d.SetIndex(ctx, doc.ID, documents.Index{Title: "From content", Text: "From content\nbody", Mentions: []string{ma, mb, mc}}); err != nil {
			t.Fatal(err)
		}
	}
	for who, want := range map[string]int{"user:a": 0, "user:b": 1, "user:c": 0} {
		pg, err := p.Notify().List(ctx, who, api.NotifyQuery{})
		if err != nil || len(pg.Notifications) != want {
			t.Fatalf("%s: %+v %v", who, pg, err)
		}
		if want == 1 && (pg.Notifications[0].Kind != documents.MentionKind || pg.Notifications[0].Link != documents.URI(doc.ID)) {
			t.Fatalf("%+v", pg.Notifications[0])
		}
	}
	if at, err := d.LastVersionAt(ctx, doc.ID); err != nil || !at.IsZero() {
		t.Fatalf("no version yet: %v %v", at, err)
	}
	v, err := d.AddVersion(ctx, doc.ID, documents.VersionNamed, "v1", []byte("state"), "user:a")
	if err != nil || v.Size != 5 || v.Name != "v1" {
		t.Fatalf("%+v %v", v, err)
	}
	if _, data, err := d.Version(ctx, doc.ID, v.ID); err != nil || string(data) != "state" {
		t.Fatalf("%q %v", data, err)
	}
	if vs, err := d.Versions(ctx, doc.ID, 10); err != nil || len(vs) != 1 {
		t.Fatalf("%v %v", vs, err)
	}
	if list, err := d.List(ctx, space); err != nil || len(list) != 1 {
		t.Fatalf("%v %v", list, err)
	}
	if doc, err = d.Rename(ctx, doc.ID, "", "user:b"); err != nil || doc.Title != "From content" || doc.UpdatedBy != "user:b" {
		t.Fatalf("without a title of its own: %+v %v", doc, err)
	}

	if ok, err := d.Delete(ctx, doc.ID); !ok || err != nil {
		t.Fatalf("delete: %v %v", ok, err)
	}
	if _, err := d.Get(ctx, doc.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("a deleted document: %v", err)
	}
	if l, _ := p.Access().Level(ctx, "user:a", doc.URI()); l != api.LevelNone {
		t.Fatalf("a deleted document's owner keeps %v", l)
	}
	if err := d.Load(ctx, doc.ID, func(documents.Row) error { return nil }); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("loading a deleted document: %v", err)
	}
}

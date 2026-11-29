package secrets_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/secrets"
)

func TestSecrets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	key, _ := seal.ParseKey(seal.Generate())
	s, err := secrets.New(pool, key)
	if err != nil {
		t.Fatal(err)
	}
	g := secrets.Key{Namespace: "notes", Name: "token"}
	ada := secrets.Key{Namespace: "notes", Name: "token", Owner: "user:ada"}
	if err := s.Set(ctx, g, []byte("global-1"), "plugin:notes"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, ada, []byte("ada-1"), "user:ada"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, g, []byte("global-2"), "plugin:notes"); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[secrets.Key]string{g: "global-2", ada: "ada-1"} {
		if v, err := s.Get(ctx, k); err != nil || string(v) != want {
			t.Fatalf("%+v: %q %v", k, v, err)
		}
	}
	var raw []byte
	_ = pool.QueryRow(ctx, "SELECT sealed FROM rookery.ns_secrets WHERE owner = ''").Scan(&raw)
	if bytes.Contains(raw, []byte("global-2")) {
		t.Fatal("not sealed at rest")
	}
	// A sealed value is bound to its namespace and owner: moving it to
	// another row does not open.
	if _, err := pool.Exec(ctx, "UPDATE rookery.ns_secrets SET sealed = $1 WHERE owner = 'user:ada'", raw); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, ada); err == nil {
		t.Fatal("a value moved to another owner opened")
	}
	_ = s.Set(ctx, ada, []byte("ada-1"), "user:ada")

	list, err := s.List(ctx, secrets.Query{Namespace: "notes", Owners: []string{"", "user:bo"}})
	if err != nil || len(list) != 1 || !list[0].Key.Global() || list[0].UpdatedBy != "plugin:notes" {
		t.Fatalf("%+v %v", list, err)
	}
	if err := s.Rename(ctx, ada, "token2", "user:ada"); err != nil {
		t.Fatal(err)
	}
	ada2 := secrets.Key{Namespace: "notes", Name: "token2", Owner: "user:ada"}
	if v, err := s.Get(ctx, ada2); err != nil || string(v) != "ada-1" {
		t.Fatalf("after a rename: %q %v", v, err)
	}
	if err := s.Rename(ctx, ada, "x", "user:ada"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("renaming a missing one: %v", err)
	}
	_ = s.Set(ctx, ada, []byte("again"), "user:ada")
	if err := s.Rename(ctx, ada, "token2", "user:ada"); !errors.Is(err, api.ErrExists) {
		t.Fatalf("renaming onto another: %v", err)
	}
	if err := s.Set(ctx, g, make([]byte, secrets.MaxValue+1), "x"); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("too big: %v", err)
	}
	if err := s.Set(ctx, secrets.Key{Namespace: "notes", Name: "a\nb"}, nil, "x"); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a bad name: %v", err)
	}
	if ok, err := s.Delete(ctx, g); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, err := s.Get(ctx, g); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if err := s.Forget(ctx, "notes"); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.List(ctx, secrets.Query{}); len(l) != 0 {
		t.Fatalf("after forget: %v", l)
	}
}

package pg_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/pg"
	"github.com/aiviarium/magpie/pg/pgtest"
)

// HasData counts data, not what apps declare at every start.
func TestBackupStoreHasData(t *testing.T) {
	ctx := context.Background()
	url := pgtest.URL(t)
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s, err := pg.OpenBackup(ctx, url, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if has, err := s.HasData(ctx); err != nil || has {
		t.Fatalf("an empty install: %v %v", has, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO magpie.app_schemas (app, collections) VALUES ('an-app', '[{"name":"things"}]'::jsonb)`); err != nil {
		t.Fatal(err)
	}
	if has, err := s.HasData(ctx); err != nil || has {
		t.Fatalf("a declaration counted as data: %v %v", has, err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO magpie.entities (scheme, id, namespace) VALUES ('thing', 'one', 'an-app')"); err != nil {
		t.Fatal(err)
	}
	if has, err := s.HasData(ctx); err != nil || !has {
		t.Fatalf("an entity: %v %v", has, err)
	}
	if v, err := s.Schema(ctx); err != nil || v == 0 {
		t.Fatalf("the schema: %v %v", v, err)
	}
}

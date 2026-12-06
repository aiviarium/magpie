package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/api/apitest"
	"github.com/aiviarium/magpie/jobs"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/sqlite/store"
)

func newKey(t *testing.T) *seal.Key {
	t.Helper()
	k, err := seal.ParseKey(seal.Generate())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// opening is one test's database: open closes the handle before it, as a
// server restart does, because SQLite lets one process use the file at a
// time (storage.backend.one_process).
type opening struct {
	mu  sync.Mutex
	key *seal.Key
	dir string
	at  *store.Store
}

func (o *opening) open(t *testing.T) *store.Store {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.at != nil {
		o.at.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := store.Open(ctx, store.Options{Path: filepath.Join(o.dir, "magpie.db"), Key: o.key, Synchronous: "off",
		Jobs: jobs.Options{Lease: 300 * time.Millisecond, Backoff: 20 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	o.at = s
	t.Cleanup(s.Close)
	return s
}

func TestFacilities(t *testing.T) {
	apitest.RunFacilities(t, func(t *testing.T) func() api.Facilities {
		o := &opening{key: newKey(t), dir: t.TempDir()}
		return func() api.Facilities { return o.open(t) }
	})
}

func TestMigrateIsIdempotent(t *testing.T) {
	ctx := context.Background()
	o := &opening{key: newKey(t), dir: t.TempDir()}
	s := o.open(t)
	n, err := store.Migrate(ctx, s.Writer())
	if err != nil || n != 0 {
		t.Fatalf("a migrated database migrates again: %d %v", n, err)
	}
	// A database from a newer magpie is refused.
	if _, err := s.Writer().ExecContext(ctx, "INSERT INTO schema_migrations (version, name, applied_at) VALUES (9999, 'future', 0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, s.Writer()); err == nil {
		t.Fatal("an unknown migration is accepted")
	}
}

func TestOneProcess(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "magpie.db")
	first, err := store.Open(ctx, store.Options{Path: path, Key: newKey(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := store.Open(ctx, store.Options{Path: path, Key: newKey(t)}); err == nil {
		t.Fatal("a second handle on the same file opened")
	}
	first.Close()
	second, err := store.Open(ctx, store.Options{Path: path, Key: newKey(t)})
	if err != nil {
		t.Fatalf("after the first closed: %v", err)
	}
	second.Close()
}

func TestSchema(t *testing.T) {
	ctx := context.Background()
	o := &opening{key: newKey(t), dir: t.TempDir()}
	s := o.open(t)
	var n int
	if err := s.Writer().QueryRowContext(ctx, "SELECT count(*) FROM groups WHERE name = 'admins' AND builtin").Scan(&n); err != nil || n != 1 {
		t.Fatalf("the admins group: %d %v", n, err)
	}
	var typ string
	if err := s.Writer().QueryRowContext(ctx, "SELECT typeof(created_at) FROM groups LIMIT 1").Scan(&typ); err != nil || typ != "integer" {
		t.Fatalf("a time is %q (%v)", typ, err)
	}
	_ = sql.ErrNoRows
}

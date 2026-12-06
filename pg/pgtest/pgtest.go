// Package pgtest gives each test a database of its own, cloned from a
// template that has every migration applied, so one Postgres serves every
// test at once and a test starts in milliseconds.
//
// MAGPIE_TEST_POSTGRES names a database on that server whose role may
// create databases, such as
// postgres://magpie:magpie-test@127.0.0.1:55433/postgres (`make pg-up`
// starts one). Without it the tests that need Postgres are skipped; in CI
// (CI set) they fail instead.
package pgtest

import (
	"net/url"

	"github.com/aiviarium/magpie/pg/migrations"

	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
)

// Env is the variable that names the test server.
const Env = "MAGPIE_TEST_POSTGRES"

var (
	once     sync.Once
	template string
	onceErr  error
)

// Key returns a new sealing key for a test.
func Key(t testing.TB) *seal.Key {
	t.Helper()
	k, err := seal.ParseKey(seal.Generate())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Pool opens a pool on url at the end of the test.
func Pool(t testing.TB, url string) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Store opens a store on url at the end of the test.
func Store(t testing.TB, url string) *store.Store {
	t.Helper()
	return StoreKey(t, url, Key(t))
}

// StoreKey opens a store on url with key at the end of the test.
func StoreKey(t testing.TB, url string, key *seal.Key) *store.Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := store.Open(ctx, store.Options{URL: url, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// URL returns the URL of a new database with every migration applied.
// It is dropped when the test ends.
func URL(t testing.TB) string {
	t.Helper()
	base := os.Getenv(Env)
	if base == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is not set; CI must run the Postgres tests", Env)
		}
		t.Skipf("%s is not set; run `make pg-up` and export what it prints to run this test", Env)
	}
	once.Do(func() { template, onceErr = ensureTemplate(base) })
	if onceErr != nil {
		t.Fatalf("pgtest: the template database: %v", onceErr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("pgtest: cannot reach %s: %v (is `make pg-up` running?)", Env, err)
	}
	defer conn.Close(context.Background())
	name := "rkt_" + randHex(6)
	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", name, template)); err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, base)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		_, _ = c.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name))
	})
	return withDatabase(base, name)
}

func withDatabase(base, name string) string {
	cfg, err := pgx.ParseConfig(base)
	if err != nil {
		panic(err)
	}
	cfg.Database = name
	return fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable&pool_max_conns=%d", cfg.User, cfg.Password, cfg.Host, cfg.Port, name, MaxConns)
}

// MaxConns is the size of the pools the tests' URLs open. The store's
// listener keeps one of them, so code that takes a second connection
// while it holds a transaction waits for itself and the test times out,
// as it would in production under a burst larger than the pool.
const MaxConns = 2

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// templateLock serializes making templates across test processes.
const templateLock int64 = 0x726f6f6b746d706c // "rooktmpl"

// ensureTemplate makes the template for the current migrations once per
// server: under a lock, in a scratch database renamed at the end, so a
// template is never seen half made.
func ensureTemplate(base string) (string, error) {
	name := "rkt_template_" + migrations.Hash()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		return "", fmt.Errorf("cannot reach %s: %w (is `make pg-up` running?)", Env, err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", templateLock); err != nil {
		return "", err
	}
	defer func() { _, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", templateLock) }()
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return "", err
	}
	if exists {
		return name, nil
	}
	scratch := name + "_" + randHex(3)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+scratch); err != nil {
		return "", err
	}
	pool, err := pgxpool.New(ctx, withDatabase(base, scratch))
	if err != nil {
		return "", err
	}
	_, err = store.Migrate(ctx, pool)
	pool.Close()
	if err != nil {
		_, _ = conn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+scratch+" WITH (FORCE)")
		return "", err
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("ALTER DATABASE %s RENAME TO %s", scratch, name)); err != nil {
		return "", err
	}
	_, _ = conn.Exec(ctx, fmt.Sprintf("ALTER DATABASE %s WITH IS_TEMPLATE true", name))
	return name, nil
}

// Fresh creates a database on server, for a dev host rather than a test,
// and returns its URL and the function that drops it.
func Fresh(ctx context.Context, server string) (string, func(), error) {
	u, err := url.Parse(server)
	if err != nil {
		return "", nil, fmt.Errorf("the Postgres address: %w", err)
	}
	conn, err := pgx.Connect(ctx, server)
	if err != nil {
		return "", nil, fmt.Errorf("cannot reach Postgres at %s (is make pg-up running?): %w", u.Redacted(), err)
	}
	name := "magpie_devhub_" + randHex(6)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		conn.Close(ctx)
		return "", nil, err
	}
	db := *u
	db.Path = "/" + name
	return db.String(), func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = conn.Exec(c, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		conn.Close(c)
	}, nil
}

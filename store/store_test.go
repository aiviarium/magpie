package store_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/apitest"
	"github.com/aiviarium/rookery/platform/jobs"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/store"
)

func open(t *testing.T, url string, key *seal.Key) *store.Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := store.Open(ctx, store.Options{URL: url, Key: key, LeaderPoll: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func newKey(t *testing.T) *seal.Key {
	k, err := seal.ParseKey(seal.Generate())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestConformance(t *testing.T) {
	apitest.Run(t, func(t *testing.T) func() api.Platform {
		url, key := pgtest.URL(t), newKey(t)
		return func() api.Platform { return open(t, url, key) }
	})
}

func TestFacilities(t *testing.T) {
	apitest.RunFacilities(t, func(t *testing.T) func() api.Facilities {
		url, key := pgtest.URL(t), newKey(t)
		return func() api.Facilities {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			s, err := store.Open(ctx, store.Options{URL: url, Key: key, LeaderPoll: 50 * time.Millisecond,
				Jobs: jobs.Options{Lease: 300 * time.Millisecond, Backoff: 20 * time.Millisecond}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			return s
		}
	})
}

func TestMigrateIsIdempotent(t *testing.T) {
	url := pgtest.URL(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	n, err := store.Migrate(ctx, pool)
	if err != nil || n != 0 {
		t.Fatalf("a migrated database migrates again: %d %v", n, err)
	}
	ms, _ := store.Migrations()
	var have int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM rookery.schema_migrations").Scan(&have); err != nil || have != len(ms) {
		t.Fatalf("%d migrations recorded, want %d (%v)", have, len(ms), err)
	}
	// A database from a newer rookery is refused.
	if _, err := pool.Exec(ctx, "INSERT INTO rookery.schema_migrations (version, name) VALUES (9999, 'future')"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, pool); err == nil {
		t.Fatal("an unknown migration is accepted")
	}
}

func TestSecretsAreSealedAtRest(t *testing.T) {
	url, key := pgtest.URL(t), newKey(t)
	s := open(t, url, key)
	ctx := context.Background()
	link := api.SecretKey{Namespace: "rookery", Name: "link"}
	if err := s.Secrets().Set(ctx, link, []byte("plain-secret-value"), "node:rookery"); err != nil {
		t.Fatal(err)
	}
	if err := s.HubLinks().Put(ctx, api.HubLink{Node: "rookery", SecretName: "rk-1", Credential: []byte("plain-credential")}); err != nil {
		t.Fatal(err)
	}
	var a, b []byte
	if err := s.Pool().QueryRow(ctx, "SELECT sealed FROM rookery.secrets").Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err := s.Pool().QueryRow(ctx, "SELECT credential FROM rookery.hub_links").Scan(&b); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(a, []byte("plain")) || bytes.Contains(b, []byte("plain")) {
		t.Fatal("a value is stored in the clear")
	}
	// Under another key nothing opens.
	other := open(t, url, newKey(t))
	if _, err := other.Secrets().Get(ctx, link); err == nil {
		t.Fatal("a secret opens under another key")
	}
	// A sealed value moved to another row does not open there.
	for _, k := range []api.SecretKey{{Namespace: "rookery", Name: "copy"}, {Namespace: "rookery", Name: "link", Owner: "user:ada"}, {Namespace: "notes", Name: "link"}} {
		if _, err := s.Pool().Exec(ctx, "INSERT INTO rookery.secrets (namespace, owner, name, sealed, updated_by) VALUES ($1, $2, $3, $4, '')",
			k.Namespace, k.Owner, k.Name, a); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Secrets().Get(ctx, k); err == nil {
			t.Fatalf("a sealed value copied to %+v opens", k)
		}
	}
	// A rename seals the value again under its new name.
	if err := s.Secrets().Rename(ctx, link, "link2", "node:rookery"); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Secrets().Get(ctx, api.SecretKey{Namespace: "rookery", Name: "link2"}); err != nil || string(v) != "plain-secret-value" {
		t.Fatalf("after a rename: %q %v", v, err)
	}
}

// A leader whose connection is cut loses the lease, and a standby takes
// over.
func TestLeaderLostWithItsConnection(t *testing.T) {
	url, key := pgtest.URL(t), newKey(t)
	a, b := open(t, url, key), open(t, url, key)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	la, err := a.Leader().Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan api.Lease, 1)
	go func() {
		if lb, err := b.Leader().Acquire(ctx); err == nil {
			got <- lb
		}
	}()
	// Cut the leader's session off, as a broken network would.
	conn, err := pgx.ConnectConfig(ctx, a.Pool().Config().ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND objid = ($1::bigint & x'ffffffff'::bigint)`, store.LeaderLockKey); err != nil {
		t.Fatal(err)
	}
	select {
	case <-la.Lost():
	case <-time.After(10 * time.Second):
		t.Fatal("the leader did not notice it lost its connection")
	}
	select {
	case lb := <-got:
		lb.Release()
	case <-time.After(10 * time.Second):
		t.Fatal("the standby did not take over")
	}
	la.Release()
}

// A person's picture is a blob; when the blob goes, so does the picture.
func TestAvatars(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s := open(t, pgtest.URL(t), newKey(t))
	u, err := s.Users().Seen(ctx, "user:ada")
	if err != nil {
		t.Fatal(err)
	}
	blob := [16]byte{0x01, 0x90, 7}
	if _, err := s.Pool().Exec(ctx, "INSERT INTO rookery.blobs (id, sha256, size, content_type, name, created_by) VALUES ($1, '\\x00', 1, 'image/png', 'me.png', 'user:ada')", blob); err != nil {
		t.Fatal(err)
	}
	u, err = s.Users().SetProfile(ctx, u.ID, api.ProfileChange{Avatar: &blob})
	if err != nil || u.Avatar == nil || *u.Avatar != blob {
		t.Fatalf("set: %+v %v", u.Avatar, err)
	}
	if ok, err := s.Users().IsAvatar(ctx, blob); err != nil || !ok {
		t.Fatalf("is a picture: %v %v", ok, err)
	}
	if _, err := s.Pool().Exec(ctx, "DELETE FROM rookery.blobs WHERE id = $1", blob); err != nil {
		t.Fatal(err)
	}
	if u, err = s.Users().Get(ctx, u.ID); err != nil || u.Avatar != nil {
		t.Fatalf("after the blob went: %+v %v", u.Avatar, err)
	}
	if u, err = s.Users().SetProfile(ctx, u.ID, api.ProfileChange{Avatar: &[16]byte{}}); err != nil || u.Avatar != nil {
		t.Fatalf("taken away: %+v %v", u.Avatar, err)
	}
}

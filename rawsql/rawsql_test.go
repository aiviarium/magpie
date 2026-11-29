package rawsql_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/rawsql"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/store"
)

type env struct {
	ctx   context.Context
	st    *store.Store
	sql   *rawsql.SQL
	tag   string
	admin *pgxpool.Pool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	url := pgtest.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	t.Cleanup(cancel)
	kb := make([]byte, 32)
	_, _ = rand.Read(kb)
	key, err := seal.NewKey(kb)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, store.Options{URL: url, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	tb := make([]byte, 4)
	_, _ = rand.Read(tb)
	tag := "t" + hex.EncodeToString(tb)
	s, err := rawsql.New(rawsql.Options{Pool: st.Pool(), Platform: st, Key: key, RoleTag: tag,
		Limits: rawsql.Limits{Statement: time.Second, TxTotal: 3 * time.Second, TxIdle: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Close()
		// Roles are cluster-wide: drop this test's before its database goes.
		c := context.Background()
		rows, err := st.Pool().Query(c, "SELECT rolname FROM pg_roles WHERE rolname LIKE $1", "rookery_"+tag+"_x_%")
		if err == nil {
			roles, _ := pgx.CollectRows(rows, pgx.RowTo[string])
			for _, r := range roles {
				_, _ = st.Pool().Exec(c, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", r)
				_, _ = st.Pool().Exec(c, "DROP OWNED BY "+rawsql.QuoteIdent(r)+" CASCADE")
				_, _ = st.Pool().Exec(c, "DROP ROLE IF EXISTS "+rawsql.QuoteIdent(r))
			}
		}
		st.Close()
	})
	return &env{ctx: ctx, st: st, sql: s, tag: tag, admin: st.Pool()}
}

func (e *env) exec(t *testing.T, q string) {
	t.Helper()
	if _, err := e.admin.Exec(e.ctx, q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// collection makes a collection table the way the data layer lays it out.
func (e *env) collection(t *testing.T) {
	e.exec(t, `CREATE SCHEMA IF NOT EXISTS p_ledger`)
	e.exec(t, `CREATE TABLE p_ledger.entries (id uuid PRIMARY KEY, space_id uuid, user_id text, created_at timestamptz NOT NULL DEFAULT now(),
		updated_at timestamptz, created_by text, updated_by text, rev bigint NOT NULL DEFAULT 1, deleted_at timestamptz,
		amount bigint, _search tsvector)`)
	e.exec(t, `INSERT INTO p_ledger.entries (id, amount) VALUES (gen_random_uuid(), 5), (gen_random_uuid(), 7)`)
	e.exec(t, `INSERT INTO p_ledger.entries (id, amount, deleted_at) VALUES (gen_random_uuid(), 100, now())`)
}

func want(t *testing.T, err, target error, what string) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("%s: got %v, want %v", what, err, target)
	}
}

func code(err error) uint64 {
	var f *api.FailureError
	if errors.As(err, &f) {
		return f.Failure.Code
	}
	return 0
}

func TestAPluginRunsSQLInItsOwnSchemaAndReadsItsCollections(t *testing.T) {
	e := newEnv(t)
	e.collection(t)
	manifest := []byte(`{"database": {"sql": true}}`)
	if err := e.sql.Provision(e.ctx, "ledger", manifest); err != nil {
		t.Fatal(err)
	}
	if err := e.sql.Provision(e.ctx, "ledger", manifest); err != nil {
		t.Fatal("again:", err)
	}
	migs, err := rawsql.MigrationsOf(fstest.MapFS{
		"0001_totals.sql": {Data: []byte("create table totals (day date primary key, amount bigint not null);\ncreate index on totals (amount);")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if done, err := e.sql.Migrate(e.ctx, "ledger", migs); err != nil || len(done) != 1 {
		t.Fatalf("migrate: %v %v", done, err)
	}
	if done, err := e.sql.Migrate(e.ctx, "ledger", migs); err != nil || len(done) != 0 {
		t.Fatalf("migrate again: %v %v", done, err)
	}
	migs[0].SQL += " -- changed"
	if _, err := e.sql.Migrate(e.ctx, "ledger", migs); err == nil || !strings.Contains(err.Error(), "has changed") {
		t.Fatalf("a changed migration: %v", err)
	}

	// The live view leaves out trashed rows and hidden columns; __all has them.
	r, err := e.sql.Query(e.ctx, "ledger", "select amount from entries order by amount", nil)
	if err != nil || len(r.Rows) != 2 || r.Rows[0][0] != int64(5) {
		t.Fatalf("query: %+v %v", r, err)
	}
	r, err = e.sql.Query(e.ctx, "ledger", "select count(*)::int as n, bool_or(deleted_at is not null) from entries__all", nil)
	if err != nil || r.Rows[0][0] != int64(3) || r.Rows[0][1] != true || r.Columns[0] != "n" {
		t.Fatalf("__all: %+v %v", r, err)
	}
	if _, err := e.sql.Query(e.ctx, "ledger", "select _search from entries", nil); err == nil {
		t.Fatal("the hidden column is visible")
	}
	n, err := e.sql.Execute(e.ctx, "ledger", "insert into totals values ($1::date, $2)", []api.Value{"2026-11-19", int64(5)})
	if err != nil || n != 1 {
		t.Fatalf("insert: %d %v", n, err)
	}
	_, err = e.sql.Execute(e.ctx, "ledger", "insert into totals values ($1, $2)", []api.Value{"2026-11-19", int64(5)})
	want(t, err, api.ErrConflict, "a duplicate key")
	_, err = e.sql.Execute(e.ctx, "ledger", "update entries set amount = 6", nil)
	want(t, err, api.ErrDenied, "writing a view")
	_, err = e.sql.Query(e.ctx, "ledger", "select * from rookery.users", nil)
	want(t, err, api.ErrDenied, "the platform's tables")
	_, err = e.sql.Query(e.ctx, "ledger", "select * from p_ledger.entries", nil)
	want(t, err, api.ErrDenied, "the collection tables")
	_, err = e.sql.Query(e.ctx, "ledger", "select pg_advisory_lock(1)", nil)
	want(t, err, api.ErrDenied, "an advisory lock")
	_, err = e.sql.Execute(e.ctx, "ledger", "set role postgres", nil)
	if err == nil {
		t.Fatal("set role worked")
	}
	_, err = e.sql.Query(e.ctx, "ledger", "select 1; select 2", nil)
	want(t, err, api.ErrInvalid, "two statements")
	r, err = e.sql.Query(e.ctx, "ledger", "select $1::uuid, $2::jsonb, $3::bytea, $4::timestamptz, 1.5::numeric, 10::numeric, array[1,2]",
		[]api.Value{api.UUID{1}, map[string]any{"a": int64(1)}, []byte{9}, time.Unix(1700000000, 0).UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if r.Rows[0][0] != (api.UUID{1}) || r.Rows[0][1].(map[string]any)["a"] != int64(1) || r.Rows[0][2].([]byte)[0] != 9 ||
		!r.Rows[0][3].(time.Time).Equal(time.Unix(1700000000, 0)) || r.Rows[0][4] != 1.5 || r.Rows[0][5] != int64(10) || len(r.Rows[0][6].([]any)) != 2 {
		t.Fatalf("values: %#v", r.Rows[0])
	}
	_, err = e.sql.Query(e.ctx, "ledger", "select pg_sleep(10)", nil)
	if code(err) != 4 {
		t.Fatalf("a statement past its time: %v", err)
	}

	// A collection added later shows up after SyncViews.
	e.exec(t, `CREATE TABLE p_ledger.events (seq bigserial, id uuid, created_at timestamptz DEFAULT now(), what text)`)
	if err := e.sql.SyncViews(e.ctx, "ledger"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sql.Query(e.ctx, "ledger", "select what from events", nil); err != nil {
		t.Fatal("a log's view:", err)
	}

	// Disabled: no statements, the data is kept.
	if err := e.sql.Provision(e.ctx, "ledger", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	_, err = e.sql.Query(e.ctx, "ledger", "select 1", nil)
	want(t, err, api.ErrNotFound, "after disable")
	if err := e.sql.Provision(e.ctx, "ledger", manifest); err != nil {
		t.Fatal(err)
	}
	r, err = e.sql.Query(e.ctx, "ledger", "select amount from totals", nil)
	if err != nil || len(r.Rows) != 1 {
		t.Fatalf("kept: %+v %v", r, err)
	}
}

func TestTransactionsCommitRollBackAndFollowTheirLease(t *testing.T) {
	e := newEnv(t)
	if err := e.sql.Enable(e.ctx, "ledger", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sql.Execute(e.ctx, "ledger", "create table t (n int)", nil); err != nil {
		t.Fatal(err)
	}
	count := func() int64 {
		r, err := e.sql.Query(e.ctx, "ledger", "select count(*) from t", nil)
		if err != nil {
			t.Fatal(err)
		}
		return r.Rows[0][0].(int64)
	}
	tx, err := e.sql.Begin(e.ctx, "ledger", "plugin:ledger", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Execute(e.ctx, "insert into t values (1)", nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Publish(rawsql.Message{Topic: "ledger.totals", Payload: "one"}); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	if count() != 0 {
		t.Fatal("rolled back but kept")
	}
	if err := e.st.Topics().Subscribe(e.ctx, "ledger.totals", "s", true); err != nil {
		t.Fatal(err)
	}
	tx, _ = e.sql.Begin(e.ctx, "ledger", "plugin:ledger", nil)
	if _, err := tx.Execute(e.ctx, "insert into t values (1)", nil); err != nil {
		t.Fatal(err)
	}
	_ = tx.Publish(rawsql.Message{Topic: "ledger.totals", Payload: "two"})
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if count() != 1 {
		t.Fatal("not committed")
	}
	m, _, err := e.st.Topics().Next(e.ctx, "ledger.totals", "s")
	if err != nil || m == nil || m.Payload != "two" {
		t.Fatalf("published: %+v %v", m, err)
	}
	if err := tx.Commit(e.ctx); err == nil {
		t.Fatal("committed twice")
	}

	// A lease that moved on fails the commit.
	l, err := e.st.Leases().Acquire(e.ctx, "ledger.leader", "me", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.sql.Begin(e.ctx, "ledger", "plugin:ledger", &rawsql.LeaseFence{Name: "ledger.leader", Fence: l.Fence + 1})
	want(t, err, api.ErrConflict, "a wrong fence")
	tx, err = e.sql.Begin(e.ctx, "ledger", "plugin:ledger", &rawsql.LeaseFence{Name: "ledger.leader", Fence: l.Fence})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = tx.Execute(e.ctx, "insert into t values (2)", nil)
	if err := e.st.Leases().Release(e.ctx, "ledger.leader", "me", l.Fence); err != nil {
		t.Fatal(err)
	}
	want(t, tx.Commit(e.ctx), api.ErrConflict, "a released lease")
	if count() != 1 {
		t.Fatal("committed without its lease")
	}

	// An idle transaction ends by itself; at most MaxTx are open.
	tx, _ = e.sql.Begin(e.ctx, "ledger", "plugin:ledger", nil)
	time.Sleep(1300 * time.Millisecond)
	if _, err := tx.Execute(e.ctx, "insert into t values (3)", nil); code(err) != 4 {
		t.Fatalf("idle: %v", err)
	}
	var open []*rawsql.Tx
	for range rawsql.MaxTx {
		tx, err := e.sql.Begin(e.ctx, "ledger", "plugin:ledger", nil)
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, tx)
	}
	if _, err := e.sql.Begin(e.ctx, "ledger", "plugin:ledger", nil); code(err) != 8 {
		t.Fatalf("one too many: %v", err)
	}
	for _, tx := range open {
		tx.Rollback()
	}
}

func TestCredentialsForDirectConnectionsRotate(t *testing.T) {
	e := newEnv(t)
	if err := e.sql.Enable(e.ctx, "svc", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.sql.Credential(e.ctx, "svc"); code(err) != 9 {
		t.Fatalf("not direct: %v", err)
	}
	if err := e.sql.Enable(e.ctx, "svc", true); err != nil {
		t.Fatal(err)
	}
	url, role, err := e.sql.Credential(e.ctx, "svc")
	if err != nil || !strings.HasPrefix(role, "rookery_"+e.tag) {
		t.Fatal(url, role, err)
	}
	c, err := pgx.Connect(e.ctx, url)
	if err != nil {
		t.Fatal("direct:", err)
	}
	_ = c.Close(e.ctx)
	if err := e.sql.Rotate(e.ctx, "svc"); err != nil {
		t.Fatal(err)
	}
	if _, err := pgx.Connect(e.ctx, url); err == nil {
		t.Fatal("the old credential still works")
	}
	if _, err := e.sql.Query(e.ctx, "svc", "select 1", nil); err != nil {
		t.Fatal("after rotate:", err)
	}
	url2, _, _ := e.sql.Credential(e.ctx, "svc")
	if c, err := pgx.Connect(e.ctx, url2); err != nil {
		t.Fatal("new credential:", err)
	} else {
		_ = c.Close(e.ctx)
	}
}

func TestNames(t *testing.T) {
	n, err := rawsql.NamesOf("my-notes", "")
	if err != nil || n.Role != "rookery_x_my_notes" || n.DataSchema != "p_my_notes" || n.ViewSchema != "v_my_notes" {
		t.Fatal(n, err)
	}
	if n, _ := rawsql.NamesOf("a", "ab1"); n.Role != "rookery_ab1_x_a" {
		t.Fatal(n)
	}
	for _, bad := range []string{"", "1a", "A", "a_b", strings.Repeat("a", 41)} {
		if _, err := rawsql.NamesOf(bad, ""); err == nil {
			t.Error("accepted", bad)
		}
	}
	if _, err := rawsql.NamesOf("a", "x"); err == nil {
		t.Error("a one-letter tag")
	}
}

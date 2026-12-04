package facets_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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
	"github.com/aiviarium/rookery/platform/rawsql"
	"github.com/aiviarium/rookery/platform/schedules"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/store"
)

// sqlentEnv serves rookery.entities, rookery.schedules and the Sql
// service of rookery.data over a store.
func newSqlentEnv(t *testing.T) (*env, *store.Store, *rawsql.SQL) {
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
	tb := make([]byte, 4)
	_, _ = rand.Read(tb)
	tag := "t" + hex.EncodeToString(tb)
	sq, err := rawsql.New(rawsql.Options{Pool: st.Pool(), Platform: st, Key: key, RoleTag: tag,
		Limits: rawsql.Limits{Statement: time.Second, TxTotal: 3 * time.Second, TxIdle: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sq.Close()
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
	en, err := entities.New(entities.Options{Pool: st.Pool(), Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	sc, err := schedules.Open(schedules.Options{Pool: st.Pool(), Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	d := facets.Deps{Platform: st, Entities: en, Schedules: sc, SQL: sq,
		Caller: testCaller}
	fs, err := facets.Build(d)
	if err != nil {
		t.Fatal(err)
	}
	sf, err := facets.SqlFacet(d)
	if err != nil {
		t.Fatal(err)
	}
	var keep []*node.Facet
	for _, f := range fs {
		if f.Def.Name != "rookery.data" {
			keep = append(keep, f)
		}
	}
	fs = append(keep, sf)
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
		case "rookery.schedules":
			conform.AssertImplements(t, f, interfaces.Schedules)
		}
	}
	e.seen()
	return e, st, sq
}

const (
	notesFor  = "plugin:notes@user:mo"
	notesSelf = "plugin:notes"
	tasksSelf = "plugin:tasks"
)

func TestEntitiesFacet(t *testing.T) {
	e, st, _ := newSqlentEnv(t)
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

func TestSchedulesFacet(t *testing.T) {
	e, st, _ := newSqlentEnv(t)
	ty := e.ty("rookery.schedules")
	spec := func(kind string) value.Struct {
		return ty.MustStruct("JobSpec", map[string]any{"kind": kind, "params": map[string]any{"n": ty.MustUnion("Value", "int", int64(2))}})
	}
	create := func(as, name string, when value.Union, kind string) (any, error) {
		return e.call(as, "rookery.schedules", "Schedules.create", ty.MustStruct("CreateSchedule",
			map[string]any{"name": name, "when": when, "job": spec(kind)}))
	}
	cron := ty.MustUnion("When", "cron", ty.MustStruct("Cron", map[string]any{"expr": "0 3 * * *", "timezone": "Europe/Paris"}))
	_, err := create(notesSelf, "nightly", cron, "tasks.run")
	wantCode(t, "another's kind", err, status.PermissionDenied)
	_, err = create(notesSelf, "bad", ty.MustUnion("When", "cron", ty.MustStruct("Cron", map[string]any{"expr": "nope"})), "notes.sync")
	wantCode(t, "a bad expression", err, status.InvalidArgument)
	out, err := create(notesSelf, "nightly", cron, "notes.sync")
	if err != nil {
		t.Fatal(err)
	}
	m := e.fields("rookery.schedules", "ScheduleInfo", out)
	if m["namespace"] != "notes" || m["createdBy"] != "plugin:notes" || m["nextAt"] == nil || ty.EnumName(m["missed"]) != "skip" {
		t.Fatalf("made %v", m)
	}
	id := m["id"]
	_, err = create(notesSelf, "nightly", cron, "notes.sync")
	wantCode(t, "twice", err, status.AlreadyExists)
	if _, err := create(ada, "apply", ty.MustUnion("When", "every", uint64(3600)), "apply"); err != nil {
		t.Fatal(err)
	}
	if l := e.must(notesSelf, "rookery.schedules", "Schedules.list", ty.MustStruct("ScheduleQuery", map[string]any{})).([]any); len(l) != 1 {
		t.Fatalf("notes lists %d", len(l))
	}
	if l := e.must(ada, "rookery.schedules", "Schedules.list", ty.MustStruct("ScheduleQuery", map[string]any{})).([]any); len(l) != 2 {
		t.Fatalf("ada lists %d", len(l))
	}
	_, err = e.call(tasksSelf, "rookery.schedules", "Schedules.get", id)
	wantCode(t, "another's", err, status.NotFound)
	_, err = e.call(tasksSelf, "rookery.schedules", "Schedules.remove", id)
	wantCode(t, "remove another's", err, status.PermissionDenied)
	out = e.must(notesSelf, "rookery.schedules", "Schedules.update", ty.MustStruct("UpdateSchedule",
		map[string]any{"id": id, "enabled": false, "missed": ty.Enum("Missed.all")}))
	if m := e.fields("rookery.schedules", "ScheduleInfo", out); m["enabled"] != false || ty.EnumName(m["missed"]) != "all" || m["nextAt"] != nil {
		t.Fatalf("updated %v", m)
	}
	ref := e.fields("rookery.schedules", "JobRef", e.must(notesSelf, "rookery.schedules", "Schedules.fire", id))
	j, err := st.Jobs().Get(e.ctx, ref["id"].(value.UUID))
	if err != nil || j.Kind != "notes.sync" || j.Params["n"] != int64(2) || j.CreatedBy != "plugin:notes" {
		t.Fatalf("fired %+v %v", j, err)
	}
	e.must(notesSelf, "rookery.schedules", "Schedules.remove", id)
	e.must(notesSelf, "rookery.schedules", "Schedules.remove", id)
	_, err = e.call(notesSelf, "rookery.schedules", "Schedules.get", id)
	wantCode(t, "removed", err, status.NotFound)

	// A member's schedule requires LevelUse on any job subject it names.
	if _, err := st.Users().Seen(e.ctx, ada); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Users().Seen(e.ctx, mo); err != nil {
		t.Fatal(err)
	}
	moSpec := func(subj string) value.Struct {
		m := map[string]any{"kind": "user.mo.tick", "params": map[string]any{}}
		if subj != "" {
			m["subject"] = subj
		}
		return ty.MustStruct("JobSpec", m)
	}
	_, err = e.call(mo, "rookery.schedules", "Schedules.create", ty.MustStruct("CreateSchedule",
		map[string]any{"name": "denied", "when": cron, "job": moSpec("space://01010101010101010101010101010101")}))
	wantCode(t, "schedule targeting ungranted subject", err, status.PermissionDenied)
	if _, err := st.Access().Grant(e.ctx, api.ResourceGrant{Resource: "space://02020202020202020202020202020202", Principal: mo, Level: api.LevelUse}); err != nil {
		t.Fatal(err)
	}
	created := e.fields("rookery.schedules", "ScheduleInfo", e.must(mo, "rookery.schedules", "Schedules.create", ty.MustStruct("CreateSchedule",
		map[string]any{"name": "allowed", "when": cron, "job": moSpec("space://02020202020202020202020202020202")})))
	_, err = e.call(mo, "rookery.schedules", "Schedules.update", ty.MustStruct("UpdateSchedule",
		map[string]any{"id": created["id"], "job": moSpec("space://01010101010101010101010101010101")}))
	wantCode(t, "updating schedule to ungranted subject", err, status.PermissionDenied)
	e.must(mo, "rookery.schedules", "Schedules.remove", created["id"])
}

func TestSqlFacet(t *testing.T) {
	e, st, sq := newSqlentEnv(t)
	ty := e.ty("rookery.data")
	if err := sq.Provision(e.ctx, "ledger", rawsql.Database{SQL: true, Direct: true}); err != nil {
		t.Fatal(err)
	}
	stmt := func(sql string, params ...any) value.Struct {
		ps := make([]any, len(params))
		copy(ps, params)
		return ty.MustStruct("SqlStatement", map[string]any{"sql": sql, "params": ps})
	}
	const led = "plugin:ledger"
	e.must(led, "rookery.data", "Sql.execute", stmt("CREATE TABLE totals (name text PRIMARY KEY, n bigint)"))
	n := e.must(led, "rookery.data", "Sql.execute", stmt("INSERT INTO totals VALUES ($1, $2), ('b', 2)",
		ty.MustUnion("Value", "text", "a"), ty.MustUnion("Value", "int", int64(1))))
	if n != uint64(2) {
		t.Fatalf("inserted %v", n)
	}
	rows := e.fields("rookery.data", "SqlRows", e.must(led, "rookery.data", "Sql.query", stmt("SELECT name, n FROM totals ORDER BY name")))
	if len(rows["rows"].([]any)) != 2 || len(rows["columns"].([]any)) != 2 {
		t.Fatalf("rows %v", rows)
	}
	_, err := e.call(ada, "rookery.data", "Sql.query", stmt("SELECT 1"))
	wantCode(t, "a person", err, status.PermissionDenied)
	_, err = e.call(led, "rookery.data", "Sql.query", stmt("SELECT * FROM rookery.users"))
	wantCode(t, "the platform's tables", err, status.PermissionDenied)

	// Stream: columns first, then the rows.
	cc := e.open(led, "rookery.data", "Sql.stream", stmt("SELECT n FROM totals ORDER BY n"))
	var items []string
	for {
		it, err := cc.Recv(e.ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		name, _ := ty.Variant("SqlItem", it)
		items = append(items, name)
	}
	if strings.Join(items, ",") != "columns,row,row" {
		t.Fatalf("stream %v", items)
	}

	// Transact: a step at a time, published on commit.
	step := func(v string, x any) value.Union { return ty.MustUnion("TxStep", v, x) }
	tx := e.open(led, "rookery.data", "Sql.transact", nil)
	send := func(u value.Union) {
		if err := tx.Send(e.ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	recv := func() string {
		it, err := tx.Recv(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		name, _ := ty.Variant("TxResult", it)
		return name
	}
	send(step("begin", ty.MustStruct("TxBegin", map[string]any{})))
	if r := recv(); r != "begun" {
		t.Fatal(r)
	}
	send(step("execute", stmt("UPDATE totals SET n = n + 10")))
	if r := recv(); r != "affected" {
		t.Fatal(r)
	}
	send(step("publish", ty.MustStruct("TopicPublish", map[string]any{"topic": "ledger.totals", "payload": ty.MustUnion("Value", "text", "up")})))
	if r := recv(); r != "published" {
		t.Fatal(r)
	}
	send(step("query", stmt("SELECT sum(n)::bigint FROM totals")))
	if r := recv(); r != "rows" {
		t.Fatal(r)
	}
	send(step("commit", nil))
	if r := recv(); r != "committed" {
		t.Fatal(r)
	}
	_ = tx.CloseSend(nil)
	if info, err := st.Topics().Inspect(e.ctx, "ledger.totals"); err != nil || info.Head == 0 {
		t.Fatalf("published %+v %v", info, err)
	}
	// One that ends without commit rolls back; publishing another's topic
	// fails the call.
	tx = e.open(led, "rookery.data", "Sql.transact", nil)
	send(step("begin", ty.MustStruct("TxBegin", map[string]any{})))
	recv()
	send(step("execute", stmt("DELETE FROM totals")))
	recv()
	send(step("publish", ty.MustStruct("TopicPublish", map[string]any{"topic": "notes.x", "payload": ty.MustUnion("Value", "null", nil)})))
	if _, err := tx.Recv(e.ctx); code(err) != status.PermissionDenied {
		t.Fatalf("another's topic: %v", err)
	}
	rows = e.fields("rookery.data", "SqlRows", e.must(led, "rookery.data", "Sql.query", stmt("SELECT count(*)::bigint FROM totals")))
	if r := rows["rows"].([]any)[0].([]any)[0]; ty.MustUnion("Value", "int", int64(2)).Value != r.(value.Union).Value {
		t.Fatalf("rolled back: %v", r)
	}

	// Credentials are an administrator's.
	_, err = e.call(led, "rookery.data", "Sql.credential", "ledger")
	wantCode(t, "a plugin's own credential", err, status.PermissionDenied)
	c1 := e.fields("rookery.data", "SqlCredential", e.must(ada, "rookery.data", "Sql.credential", "ledger"))
	c2 := e.fields("rookery.data", "SqlCredential", e.must(ada, "rookery.data", "Sql.rotateCredential", "ledger"))
	if c1["url"] == c2["url"] || c1["role"] != c2["role"] {
		t.Fatalf("rotated %v %v", c1["role"], c2["role"])
	}
	_, err = e.call(ada, "rookery.data", "Sql.credential", "nobody")
	if code(err) != status.NotFound && code(err) != status.FailedPrecondition {
		t.Fatalf("no such plugin: %v", err)
	}
}

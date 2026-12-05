package facets_test

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/facets"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	pgdata "github.com/aiviarium/magpie/pg/data"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
)

const boardManifest = `{
  "spaceKinds": [{"id": "board", "title": "Board"}],
  "collections": [
    {"name": "cards", "history": true, "trash": true, "fields": [
      {"name": "title", "type": "text", "required": true, "search": true},
      {"name": "points", "type": "integer"},
      {"name": "state", "type": "enum", "values": ["open", "done"], "default": "open"}]}]}`

const (
	board   = "node:board"
	boardMo = mo
)

// newDataEnv serves magpie.data and magpie.spaces over a store, with
// the board app installed. ada is the administrator, mo a person.
func newDataEnv(t *testing.T) (*env, data.Storage) {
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
	d, err := pgdata.New(pgdata.Options{Pool: st.Pool(), Platform: st, Signals: st, Poll: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	decl, err := data.ParseDeclarations([]byte(boardManifest))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Install(ctx, "board", decl); err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: st, Data: d,
		Caller: testCaller})
	if err != nil {
		t.Fatal(err)
	}
	srv := node.New(node.Options{ID: "magpie"})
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
	}
	e.seen()
	return e, d
}

func TestDataFacetsImplement(t *testing.T) {
	_, st := newEntEnv(t)
	d, err := pgdata.New(pgdata.Options{Pool: st.Pool(), Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: st, Data: d, Caller: func(context.Context, *session.ServerCall) api.Actor { return api.System }})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, f := range fs {
		switch f.Def.Name {
		case "magpie.data":
			conform.AssertImplements(t, f, interfaces.Data)
			found[f.Def.Name] = true
		case "magpie.spaces":
			conform.AssertImplements(t, f, interfaces.Spaces)
			hs := map[string]session.Handler{}
			for _, s := range f.Def.Services {
				for _, m := range s.Methods {
					hs[s.Name+"."+m.Name] = nil
				}
			}
			if miss := conform.Missing(interfaces.Spaces, hs); len(miss) > 0 {
				t.Fatalf("magpie.spaces lacks %v", miss)
			}
			found[f.Def.Name] = true
		}
	}
	if len(found) != 2 {
		t.Fatalf("built %v", found)
	}
}

func TestDataFacet(t *testing.T) {
	e, _ := newDataEnv(t)
	dt, sp := e.ty("magpie.data"), e.ty("magpie.spaces")
	coll := dt.MustStruct("CollectionRef", map[string]any{"namespace": "board", "name": "cards"})
	// full fills in the list and bool fields a struct needs.
	defaults := map[string]map[string]any{
		"Query":      {"spaces": []any{}, "orderBy": []any{}, "select": []any{}, "include": []any{}, "trashed": false},
		"CountQuery": {"spaces": []any{}, "trashed": false},
		"Import":     {"on": []any{}},
		"Update":     {"ops": []any{}, "patch": map[string]any{}},
	}
	full := func(typ string, m map[string]any) value.Struct {
		for k, v := range defaults[typ] {
			if _, ok := m[k]; !ok {
				m[k] = v
			}
		}
		return dt.MustStruct(typ, m)
	}
	vals := func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			switch v := kv[i+1].(type) {
			case string:
				m[kv[i].(string)] = dt.MustUnion("Value", "text", v)
			case int64:
				m[kv[i].(string)] = dt.MustUnion("Value", "int", v)
			}
		}
		return m
	}

	// Spaces: mo's personal space, then a board.
	l := e.must(mo, "magpie.spaces", "Spaces.list", nil).([]any)
	if len(l) != 1 || e.fields("magpie.spaces", "SpaceInfo", l[0])["personal"] != true {
		t.Fatalf("mo's spaces %v", l)
	}
	kinds := e.must(mo, "magpie.spaces", "Spaces.kinds", nil).([]any)
	// The board app's board, then Magpie's own project and team.
	if len(kinds) != 3 || e.fields("magpie.spaces", "SpaceKind", kinds[0])["kind"] != "board" ||
		e.fields("magpie.spaces", "SpaceKind", kinds[1])["kind"] != "project" {
		t.Fatalf("kinds %v", kinds)
	}
	s := e.fields("magpie.spaces", "SpaceInfo", e.must(mo, "magpie.spaces", "Spaces.create",
		sp.MustStruct("CreateSpace", map[string]any{"name": "Team", "kind": "board"})))
	space := s["id"].(value.UUID)
	if s["slug"] != "team" || sp.EnumName(s["level"]) != "manage" {
		t.Fatalf("created %v", s)
	}
	_, err := e.call(mo, "magpie.spaces", "Spaces.create", sp.MustStruct("CreateSpace", map[string]any{"name": "Team", "slug": "team", "kind": "board"}))
	wantCode(t, "a taken slug", err, status.AlreadyExists)
	got := e.fields("magpie.spaces", "SpaceInfo", e.must(mo, "magpie.spaces", "Spaces.get", sp.MustUnion("SpaceRef", "slug", "team")))
	if got["id"] != space {
		t.Fatalf("by slug %v", got)
	}
	_, err = e.call(ada, "magpie.spaces", "Spaces.update", sp.MustStruct("UpdateSpace", map[string]any{"id": space, "name": "Mine"}))
	if err != nil {
		t.Fatalf("the administrator renames: %v", err)
	}

	// Rows, as mo.
	insert := func(title string) map[string]any {
		t.Helper()
		return e.fields("magpie.data", "Row", e.must(boardMo, "magpie.data", "Rows.insert", dt.MustStruct("Insert", map[string]any{
			"collection": coll, "space": space, "values": vals("title", title, "points", int64(2))})))
	}
	r := insert("one")
	insert("two")
	if r["rev"] != uint64(1) || r["createdBy"] != mo {
		t.Fatalf("inserted %v", r)
	}
	where := dt.MustUnion("Where", "field", dt.MustStruct("FieldCondition", map[string]any{"field": "title",
		"condition": dt.MustStruct("Condition", map[string]any{"eq": text(dt, "two")})}))
	page := e.fields("magpie.data", "RowPage", e.must(mo, "magpie.data", "Rows.find", full("Query", map[string]any{
		"collection": coll, "where": where})))
	if rows := page["rows"].([]any); len(rows) != 1 {
		t.Fatalf("find %v", page)
	}
	n := e.must(mo, "magpie.data", "Rows.count", full("CountQuery", map[string]any{"collection": coll}))
	if n != uint64(2) {
		t.Fatalf("count %v", n)
	}
	_, err = e.call(boardMo, "magpie.data", "Rows.find", full("Query", map[string]any{"collection": coll,
		"where": dt.MustUnion("Where", "field", dt.MustStruct("FieldCondition", map[string]any{"field": "nosuch",
			"condition": dt.MustStruct("Condition", map[string]any{"eq": text(dt, "x")})}))}))
	wantCode(t, "an unknown field", err, status.InvalidArgument)
	// Another app's node reaches what its grants give: here no rows.
	other := e.fields("magpie.data", "RowPage", e.must("node:other", "magpie.data", "Rows.find", full("Query", map[string]any{"collection": coll})))
	if rows := other["rows"].([]any); len(rows) != 0 {
		t.Fatalf("another app's node finds %v", rows)
	}

	op := dt.MustStruct("FieldOp", map[string]any{"field": "points", "op": dt.Enum("FieldOpKind.increment"), "value": dt.MustUnion("Value", "int", int64(3))})
	u := e.fields("magpie.data", "Row", e.must(mo, "magpie.data", "Rows.update", full("Update", map[string]any{
		"collection": coll, "id": r["id"], "patch": vals("state", "done"), "ops": []any{op}, "ifRev": uint64(1)})))
	if u["rev"] != uint64(2) {
		t.Fatalf("updated %v", u)
	}
	_, err = e.call(mo, "magpie.data", "Rows.update", full("Update", map[string]any{
		"collection": coll, "id": r["id"], "patch": vals("title", "x"), "ifRev": uint64(1)}))
	wantCode(t, "a stale rev", err, status.Aborted)
	h := e.fields("magpie.data", "HistoryPage", e.must(mo, "magpie.data", "Rows.history", dt.MustStruct("HistoryRequest", map[string]any{
		"collection": coll, "id": r["id"]})))
	if es := h["entries"].([]any); len(es) != 2 {
		t.Fatalf("history %v", h)
	}

	// A batch: a row, a message and a job, or nothing.
	res := e.must(board, "magpie.data", "Rows.batch", dt.MustStruct("Batch", map[string]any{"ops": []any{
		dt.MustUnion("Op", "insert", dt.MustStruct("Insert", map[string]any{"collection": coll, "space": space, "values": vals("title", "three")})),
		dt.MustUnion("Op", "publish", dt.MustStruct("TopicPublish", map[string]any{"topic": "board.cards", "payload": text(dt, "hi")})),
		dt.MustUnion("Op", "enqueue", dt.MustStruct("JobEnqueue", map[string]any{"kind": "board.reindex", "params": map[string]any{}})),
	}})).([]any)
	if len(res) != 3 {
		t.Fatalf("batch %v", res)
	}
	if name, _ := dt.Variant("OpResult", res[2]); name != "job" {
		t.Fatalf("the third result is %s", name)
	}
	_, err = e.call(board, "magpie.data", "Rows.batch", dt.MustStruct("Batch", map[string]any{"ops": []any{
		dt.MustUnion("Op", "publish", dt.MustStruct("TopicPublish", map[string]any{"topic": "notes.x", "payload": text(dt, "hi")}))}}))
	wantCode(t, "another's topic", err, status.PermissionDenied)
	_, err = e.call(board, "magpie.data", "Rows.batch", dt.MustStruct("Batch", map[string]any{"ops": []any{
		dt.MustUnion("Op", "insert", dt.MustStruct("Insert", map[string]any{"collection": coll, "space": space, "values": vals("title", "four")})),
		dt.MustUnion("Op", "insert", dt.MustStruct("Insert", map[string]any{"collection": coll, "space": space, "values": vals("points", int64(1))})),
	}}))
	wantCode(t, "a failing op", err, status.InvalidArgument)
	if !strings.Contains(err.Error(), "ops[1]") {
		t.Fatalf("the failure names its op: %v", err)
	}
	if n := e.must(mo, "magpie.data", "Rows.count", full("CountQuery", map[string]any{"collection": coll})); n != uint64(3) {
		t.Fatalf("after the batches %v", n)
	}

	// Import and collections.
	ir := e.fields("magpie.data", "ImportResult", e.must(mo, "magpie.data", "Rows.import", full("Import", map[string]any{
		"collection": coll, "space": space, "rows": []any{vals("title", "i1"), vals("points", int64(1))}, "mode": dt.Enum("ImportMode.insert")})))
	if ir["inserted"] != uint64(1) || len(ir["failed"].([]any)) != 1 {
		t.Fatalf("import %v", ir)
	}
	cs := e.must(boardMo, "magpie.data", "Rows.collections", dt.MustStruct("CollectionsQuery", nil)).([]any)
	if len(cs) != 1 || dt.EnumName(e.fields("magpie.data", "CollectionInfo", cs[0])["kind"]) != "table" {
		t.Fatalf("collections %v", cs)
	}

	// Live: the first page, then a change.
	lc := e.open(mo, "magpie.data", "Live.live", full("Query", map[string]any{"collection": coll, "where": where}))
	ev, err := lc.Recv(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if name, _ := dt.Variant("LiveEvent", ev); name != "page" {
		t.Fatalf("first live event %s", name)
	}
	insert("two")
	ev, err = lc.Recv(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	name, v := dt.Variant("LiveEvent", ev)
	if name != "change" || dt.EnumName(e.fields("magpie.data", "RowChange", v)["op"]) != "added" {
		t.Fatalf("live change %s %v", name, v)
	}
	// The feed: the app's own, from the start.
	fc := e.open(board, "magpie.data", "Live.changes", dt.MustStruct("FeedRequest", map[string]any{"collections": []any{coll}, "after": uint64(0)}))
	first, err := fc.Recv(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	fe := e.fields("magpie.data", "FeedEvent", first)
	if dt.EnumName(fe["op"]) != "insert" || fe["by"] != mo {
		t.Fatalf("first feed event %v", fe)
	}
	_, err = e.open(mo, "magpie.data", "Live.changes", dt.MustStruct("FeedRequest", map[string]any{"collections": []any{coll}})).Response(e.ctx)
	wantCode(t, "a person's feed", err, status.PermissionDenied)
}

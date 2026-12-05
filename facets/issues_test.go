package facets_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	pgentities "github.com/aiviarium/magpie/pg/entities"
	pgsettings "github.com/aiviarium/magpie/pg/settings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/api/apitest"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/documents"
	"github.com/aiviarium/magpie/entities"
	"github.com/aiviarium/magpie/facets"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/issues"
	pgdata "github.com/aiviarium/magpie/pg/data"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/settings"
)

func TestIssuesImplementsInterface(t *testing.T) {
	is, err := issues.New(issues.Options{Pool: &pgxpool.Pool{}, Platform: apitest.NewFake().Open()})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: apitest.NewFake().Open(), Issues: is,
		Caller: func(context.Context, *session.ServerCall) api.Actor { return api.System }})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		if f.Def.Name != "magpie.issues" {
			continue
		}
		conform.AssertImplements(t, f, interfaces.Issues)
		hs := map[string]session.Handler{}
		for _, s := range f.Def.Services {
			for _, m := range s.Methods {
				hs[s.Name+"."+m.Name] = nil
			}
		}
		if miss := conform.Missing(interfaces.Issues, hs); len(miss) > 0 {
			t.Fatalf("magpie.issues lacks %v", miss)
		}
		return
	}
	t.Fatal("no magpie.issues")
}

// issueEnv serves magpie.issues, magpie.spaces and magpie.entities on
// a store. ada is the administrator; mo a person who sees what grants
// give; the team PLAT holds the project ROOK.
type issueEnv struct {
	*env
	st      *store.Store
	is      *issues.Issues
	set     *settings.Settings
	ents    *entities.Entities
	docs    *documents.Documents
	data    data.Storage
	it      *sval.Types
	team    [16]byte
	project [16]byte
}

func newIssueEnv(t *testing.T) *issueEnv {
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
	t.Cleanup(st.Close)
	d, err := pgdata.New(pgdata.Options{Pool: st.Pool(), Platform: st, Signals: st})
	if err != nil {
		t.Fatal(err)
	}
	set, err := settings.New(settings.Options{Storage: pgsettings.Storage{Pool: st.Pool()}, Key: key, Builtin: []settings.Declaration{issues.Setting}})
	if err != nil {
		t.Fatal(err)
	}
	ents, err := entities.New(entities.Options{Storage: pgentities.Storage{Pool: st.Pool()}, Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	// Documents without a replica: issues get an empty description, and
	// one with Markdown can't be made.
	docs, err := documents.New(documents.Options{Pool: st.Pool(), Platform: st, Entities: ents})
	if err != nil {
		t.Fatal(err)
	}
	is, err := issues.New(issues.Options{Pool: st.Pool(), Platform: st, Settings: set, Entities: ents, Documents: docs, Signals: st,
		Poll: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: st, Data: d, Entities: ents, Settings: set, Documents: docs, Issues: is, Caller: testCaller})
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
	ie := &issueEnv{env: e, st: st, is: is, set: set, ents: ents, docs: docs, data: d, it: e.ty("magpie.issues")}
	admin := api.Actor{Principal: ada}
	team, err := d.CreateSpace(ctx, admin, data.NewSpace{Name: "Platform", Kind: "team", Key: "PLAT"})
	if err != nil {
		t.Fatal(err)
	}
	project, err := d.CreateSpace(ctx, admin, data.NewSpace{Name: "Rook", Kind: "project", Key: "ROOK", Parent: &team.ID})
	if err != nil {
		t.Fatal(err)
	}
	ie.team, ie.project = team.ID, project.ID
	return ie
}

func (e *issueEnv) grant(principal string, space [16]byte, l api.Level) {
	e.t.Helper()
	if _, err := e.st.Access().Grant(e.ctx, api.ResourceGrant{Resource: issues.SpaceURI(space), Principal: principal, Level: l, CreatedBy: ada}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *issueEnv) issue(v any) map[string]any {
	e.t.Helper()
	return e.fields("magpie.issues", "Issue", v)
}

func (e *issueEnv) create(as, title string, more map[string]any) map[string]any {
	e.t.Helper()
	m := map[string]any{"space": value.UUID(e.project), "title": title, "assignees": []any{}, "labels": []any{}}
	for k, v := range more {
		m[k] = v
	}
	return e.issue(e.must(as, "magpie.issues", "Issues.create", e.it.MustStruct("CreateIssue", m)))
}

func (e *issueEnv) update(as string, id any, more map[string]any) (map[string]any, error) {
	e.t.Helper()
	m := map[string]any{"id": id, "clear": []any{}}
	for k, v := range more {
		m[k] = v
	}
	out, err := e.call(as, "magpie.issues", "Issues.update", e.it.MustStruct("UpdateIssue", m))
	if err != nil {
		return nil, err
	}
	return e.issue(out), nil
}

// upd is update that fails the test on an error.
func (e *issueEnv) upd(as string, id any, more map[string]any) map[string]any {
	e.t.Helper()
	out, err := e.update(as, id, more)
	if err != nil {
		e.t.Fatalf("update as %s: %v", as, err)
	}
	return out
}

func (e *issueEnv) filter(more map[string]any) map[string]any {
	m := map[string]any{"spaces": []any{}, "states": []any{}, "categories": []any{}, "priorities": []any{}, "assignees": []any{},
		"labels": []any{}, "cycles": []any{}}
	for k, v := range more {
		m[k] = v
	}
	return m
}

// keys lists the keys of the issues that match, in an order.
func (e *issueEnv) keys(as string, f map[string]any, sort string) []string {
	e.t.Helper()
	q := map[string]any{"filter": e.it.MustStruct("IssueFilter", e.filter(f))}
	if sort != "" {
		q["sort"] = e.it.Enum("IssueSort." + sort)
	}
	page := e.fields("magpie.issues", "IssuePage", e.must(as, "magpie.issues", "Issues.list", e.it.MustStruct("IssueQuery", q)))
	var out []string
	for _, x := range page["issues"].([]any) {
		out = append(out, e.issue(x)["key"].(string))
	}
	return out
}

func (e *issueEnv) kinds(person string) []string {
	e.t.Helper()
	page, err := e.st.Notify().List(e.ctx, person, api.NotifyQuery{Limit: 100})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, n := range page.Notifications {
		out = append(out, n.Kind)
	}
	return out
}

func (e *issueEnv) userURI(principal string) string {
	e.t.Helper()
	u, err := e.st.Users().GetByPrincipal(e.ctx, principal)
	if err != nil {
		e.t.Fatal(err)
	}
	return "user://" + hex.EncodeToString(u.ID[:])
}

func TestIssues(t *testing.T) {
	e := newIssueEnv(t)
	it := e.it

	// mo sees no space yet: the project is not found to them.
	_, err := e.call(mo, "magpie.issues", "Issues.create", it.MustStruct("CreateIssue", map[string]any{
		"space": value.UUID(e.project), "title": "Fix the login", "assignees": []any{}, "labels": []any{}}))
	wantCode(t, "create without a grant", err, status.NotFound)

	// use on the team reaches its project.
	e.grant(mo, e.team, api.LevelUse)
	_, err = e.call(mo, "magpie.issues", "Labels.createLabel", it.MustStruct("CreateLabel", map[string]any{"space": value.UUID(e.project), "name": "Bug"}))
	wantCode(t, "a label with use only", err, status.PermissionDenied)
	bug := e.fields("magpie.issues", "Label", e.must(ada, "magpie.issues", "Labels.createLabel",
		it.MustStruct("CreateLabel", map[string]any{"space": value.UUID(e.project), "name": "Bug", "color": "#e5484d"})))
	_, err = e.call(ada, "magpie.issues", "Labels.createLabel", it.MustStruct("CreateLabel", map[string]any{"space": value.UUID(e.project), "name": "bug"}))
	wantCode(t, "a second label of a name", err, status.AlreadyExists)

	one := e.create(mo, "Fix the login", map[string]any{"assignees": []any{ada}, "labels": []any{bug["id"]},
		"priority": it.Enum("Priority.high"), "due": "2026-12-24", "estimate": 3.0})
	if one["key"] != "ROOK-1" || one["state"] != "backlog" || it.EnumName(one["category"]) != "backlog" ||
		it.EnumName(one["priority"]) != "high" || one["due"] != "2026-12-24" || one["subscribed"] != true || one["estimate"] != 3.0 {
		t.Fatalf("ROOK-1 is %v", one)
	}
	if len(one["labels"].([]any)) != 1 || one["assignees"].([]any)[0] != ada {
		t.Fatalf("ROOK-1's labels and assignees: %v %v", one["labels"], one["assignees"])
	}
	if !slices.Contains(e.kinds(ada), issues.KindAssigned) {
		t.Fatal("ada was not told she was assigned")
	}
	// The description is a document attached to the issue, which the
	// space's grants reach.
	doc := e.fields("magpie.documents", "DocumentInfo", e.must(mo, "magpie.documents", "Documents.get", one["description"]))
	if doc["parent"] != one["uri"] || doc["title"] != "Fix the login" {
		t.Fatalf("ROOK-1's description: %v", doc)
	}
	_, err = e.call(mo, "magpie.issues", "Issues.create", it.MustStruct("CreateIssue", map[string]any{
		"space": value.UUID(e.project), "title": "Described", "description": "# Steps", "assignees": []any{}, "labels": []any{}}))
	wantCode(t, "a description without the replica", err, status.Unavailable)
	byKey := e.issue(e.must(ada, "magpie.issues", "Issues.get", it.MustUnion("IssueRef", "key", "ROOK-1")))
	if byKey["id"] != one["id"] {
		t.Fatal("ROOK-1 by its key is another issue")
	}

	// States: dates follow the category.
	_, err = e.update(mo, one["id"], map[string]any{"state": "shipped"})
	wantCode(t, "a state the workflow lacks", err, status.InvalidArgument)
	one = e.upd(mo, one["id"], map[string]any{"state": "in-progress"})
	if one["startedAt"] == nil || one["completedAt"] != nil || it.EnumName(one["category"]) != "started" {
		t.Fatalf("in progress: %v", one)
	}
	started := one["startedAt"]
	one = e.upd(mo, one["id"], map[string]any{"state": "done"})
	if one["completedAt"] == nil {
		t.Fatal("done without completedAt")
	}
	one = e.upd(mo, one["id"], map[string]any{"state": "todo"})
	if one["completedAt"] != nil || one["startedAt"] != started {
		t.Fatalf("back to todo: %v", one)
	}
	if !slices.Contains(e.kinds(ada), issues.KindState) {
		t.Fatal("ada, the assignee, was not told of the state")
	}
	one = e.upd(mo, one["id"], map[string]any{"clear": []any{"due", "estimate"}})
	if one["due"] != nil || one["estimate"] != nil {
		t.Fatalf("cleared: %v", one)
	}

	// The manual order: new issues go on top; moves place them.
	two := e.create(mo, "Rate limit the API", map[string]any{"priority": it.Enum("Priority.urgent")})
	three := e.create(ada, "Document the board", nil)
	if got := e.keys(mo, nil, ""); !slices.Equal(got, []string{"ROOK-3", "ROOK-2", "ROOK-1"}) {
		t.Fatalf("new issues come first: %v", got)
	}
	move := func(id any, m map[string]any) map[string]any {
		t.Helper()
		in := map[string]any{"id": id}
		for k, v := range m {
			in[k] = v
		}
		return e.issue(e.must(mo, "magpie.issues", "Issues.move", it.MustStruct("MoveIssue", in)))
	}
	move(one["id"], nil)
	move(three["id"], map[string]any{"after": two["id"]})
	if got := e.keys(mo, nil, ""); !slices.Equal(got, []string{"ROOK-1", "ROOK-2", "ROOK-3"}) {
		t.Fatalf("after moves: %v", got)
	}
	moved := move(two["id"], map[string]any{"before": one["id"], "state": "in-review"})
	if moved["state"] != "in-review" || !slices.Equal(e.keys(mo, nil, ""), []string{"ROOK-2", "ROOK-1", "ROOK-3"}) {
		t.Fatalf("a move to a column: %v %v", moved["state"], e.keys(mo, nil, ""))
	}
	if got := e.keys(mo, nil, "priority"); !slices.Equal(got, []string{"ROOK-2", "ROOK-1", "ROOK-3"}) {
		t.Fatalf("by priority: %v", got)
	}

	// Filters and pages.
	if got := e.keys(ada, map[string]any{"assignees": []any{"user:me"}}, ""); !slices.Equal(got, []string{"ROOK-1"}) {
		t.Fatalf("ada's: %v", got)
	}
	if got := e.keys(mo, map[string]any{"assignees": []any{"none"}, "categories": []any{it.Enum("StateCategory.backlog")}}, ""); !slices.Equal(got, []string{"ROOK-3"}) {
		t.Fatalf("unassigned in the backlog: %v", got)
	}
	if got := e.keys(mo, map[string]any{"text": "rook-2"}, ""); !slices.Equal(got, []string{"ROOK-2"}) {
		t.Fatalf("by key: %v", got)
	}
	var paged []string
	var after any
	for range 5 {
		q := map[string]any{"filter": it.MustStruct("IssueFilter", e.filter(nil)), "limit": uint64(2), "sort": it.Enum("IssueSort.created")}
		if after != nil {
			q["after"] = after
		}
		page := e.fields("magpie.issues", "IssuePage", e.must(mo, "magpie.issues", "Issues.list", it.MustStruct("IssueQuery", q)))
		for _, x := range page["issues"].([]any) {
			paged = append(paged, e.issue(x)["key"].(string))
		}
		if after = page["next"]; after == nil {
			break
		}
	}
	if !slices.Equal(paged, []string{"ROOK-3", "ROOK-2", "ROOK-1"}) {
		t.Fatalf("pages, newest first: %v", paged)
	}

	// Sub-issues and relations.
	two = e.upd(mo, two["id"], map[string]any{"parent": one["id"]})
	if two["parent"] != one["id"] {
		t.Fatal("ROOK-2 is no sub-issue of ROOK-1")
	}
	_, err = e.update(mo, one["id"], map[string]any{"parent": two["id"]})
	wantCode(t, "a loop of sub-issues", err, status.InvalidArgument)
	if got := e.keys(mo, map[string]any{"parent": one["id"]}, ""); !slices.Equal(got, []string{"ROOK-2"}) {
		t.Fatalf("ROOK-1's sub-issues: %v", got)
	}
	relate := it.MustStruct("Relate", map[string]any{"issue": one["id"], "kind": it.Enum("RelationKind.blocks"), "other": three["id"]})
	e.must(mo, "magpie.issues", "Issues.relate", relate)
	three = e.issue(e.must(mo, "magpie.issues", "Issues.get", it.MustUnion("IssueRef", "id", three["id"])))
	rels := three["relations"].([]any)
	if len(rels) != 1 {
		t.Fatalf("ROOK-3's relations: %v", rels)
	}
	if r := e.fields("magpie.issues", "Relation", rels[0]); it.EnumName(r["kind"]) != "blockedBy" || r["key"] != "ROOK-1" {
		t.Fatalf("ROOK-3's relation: %v", r)
	}
	related := it.MustStruct("Relate", map[string]any{"issue": three["id"], "kind": it.Enum("RelationKind.related"), "other": two["id"]})
	e.must(mo, "magpie.issues", "Issues.relate", related)
	if got := e.issue(e.must(mo, "magpie.issues", "Issues.unrelate", related)); len(got["relations"].([]any)) != 1 {
		t.Fatalf("after unrelating: %v", got["relations"])
	}
	// A relation to an issue of a space mo doesn't see is left out of
	// what mo gets, key and all; ada, who sees both, gets it.
	sec, err := e.data.CreateSpace(e.ctx, api.Actor{Principal: ada}, data.NewSpace{Name: "Security", Kind: "project", Key: "SEC"})
	if err != nil {
		t.Fatal(err)
	}
	hidden := e.issue(e.must(ada, "magpie.issues", "Issues.create", it.MustStruct("CreateIssue", map[string]any{
		"space": value.UUID(sec.ID), "title": "Rotate the keys", "assignees": []any{}, "labels": []any{}})))
	e.must(ada, "magpie.issues", "Issues.relate", it.MustStruct("Relate", map[string]any{"issue": three["id"], "kind": it.Enum("RelationKind.related"), "other": hidden["id"]}))
	if got := e.issue(e.must(mo, "magpie.issues", "Issues.get", it.MustUnion("IssueRef", "id", three["id"]))); len(got["relations"].([]any)) != 1 {
		t.Fatalf("mo sees ROOK-3's relations %v", got["relations"])
	}
	if got := e.issue(e.must(ada, "magpie.issues", "Issues.get", it.MustUnion("IssueRef", "id", three["id"]))); len(got["relations"].([]any)) != 2 {
		t.Fatalf("ada sees ROOK-3's relations %v", got["relations"])
	}
	e.must(ada, "magpie.issues", "Issues.unrelate", it.MustStruct("Relate", map[string]any{"issue": three["id"], "kind": it.Enum("RelationKind.related"), "other": hidden["id"]}))

	// mo made ROOK-1, so mo hears of it until mo stops.
	if got := e.issue(e.must(mo, "magpie.issues", "Issues.unsubscribe", one["id"])); got["subscribed"] != false {
		t.Fatal("mo is still subscribed")
	}
	e.must(mo, "magpie.issues", "Issues.subscribe", one["id"])

	// Comments: a mention tells the person; only the writer edits.
	body := "Can you look at this, [Mo](" + e.userURI(mo) + ")?"
	cm := e.fields("magpie.issues", "Comment", e.must(ada, "magpie.issues", "Comments.comment",
		it.MustStruct("AddComment", map[string]any{"issue": one["id"], "body": body})))
	if k := e.kinds(mo); !slices.Contains(k, issues.KindMention) || slices.Contains(k, issues.KindComment) {
		t.Fatalf("mo, mentioned, was told %v", k)
	}
	_, err = e.call(mo, "magpie.issues", "Comments.editComment", it.MustStruct("EditComment", map[string]any{"id": cm["id"], "body": "Mine now"}))
	wantCode(t, "editing another's comment", err, status.PermissionDenied)
	answer := e.fields("magpie.issues", "Comment", e.must(mo, "magpie.issues", "Comments.comment",
		it.MustStruct("AddComment", map[string]any{"issue": one["id"], "body": "On it.", "parent": cm["id"]})))
	if answer["parent"] != cm["id"] {
		t.Fatal("the answer is not in the thread")
	}
	if !slices.Contains(e.kinds(ada), issues.KindComment) {
		t.Fatal("ada, who commented, was not told of the answer")
	}
	if list := e.must(mo, "magpie.issues", "Comments.comments", one["id"]).([]any); len(list) != 2 {
		t.Fatalf("%d comments", len(list))
	}

	// History, without the moves.
	hist := e.fields("magpie.issues", "HistoryPage", e.must(mo, "magpie.issues", "Issues.history",
		it.MustStruct("HistoryQuery", map[string]any{"issue": one["id"]})))
	var kinds []string
	for _, x := range hist["activity"].([]any) {
		kinds = append(kinds, e.fields("magpie.issues", "Activity", x)["kind"].(string))
	}
	if kinds[0] != "created" || slices.Contains(kinds, "moved") || !slices.Contains(kinds, "comment") || !slices.Contains(kinds, "relation") {
		t.Fatalf("ROOK-1's history: %v", kinds)
	}

	// Cycles.
	cy := e.fields("magpie.issues", "Cycle", e.must(ada, "magpie.issues", "Cycles.createCycle",
		it.MustStruct("CreateCycle", map[string]any{"space": value.UUID(e.project), "starts": "2026-12-07", "ends": "2026-12-21"})))
	if cy["number"] != uint64(1) {
		t.Fatalf("cycle %v", cy)
	}
	_, err = e.call(ada, "magpie.issues", "Cycles.createCycle",
		it.MustStruct("CreateCycle", map[string]any{"space": value.UUID(e.project), "starts": "2026-12-21", "ends": "2026-12-07"}))
	wantCode(t, "a cycle that ends before it starts", err, status.InvalidArgument)
	e.upd(mo, one["id"], map[string]any{"cycle": cy["id"]})
	cycles := e.must(mo, "magpie.issues", "Cycles.cycles", value.UUID(e.project)).([]any)
	if c := e.fields("magpie.issues", "Cycle", cycles[0]); c["issues"] != uint64(1) {
		t.Fatalf("the cycle holds %v issues", c["issues"])
	}

	// Views: personal ones are their owner's, shared ones need manage.
	view := func(as, name string, shared bool) (any, error) {
		return e.call(as, "magpie.issues", "Views.saveView", it.MustStruct("SaveView", map[string]any{"space": value.UUID(e.project),
			"name": name, "shared": shared, "filter": it.MustStruct("IssueFilter", e.filter(map[string]any{"assignees": []any{"user:me"}})),
			"display": map[string]any{"layout": text(it, "board")}}))
	}
	if _, err := view(mo, "Mine", false); err != nil {
		t.Fatal(err)
	}
	_, err = view(mo, "Everyone's", true)
	wantCode(t, "a shared view with use only", err, status.PermissionDenied)
	if _, err := view(ada, "Everyone's", true); err != nil {
		t.Fatal(err)
	}
	if n := len(e.must(mo, "magpie.issues", "Views.views", value.UUID(e.project)).([]any)); n != 2 {
		t.Fatalf("mo sees %d views", n)
	}
	if n := len(e.must(ada, "magpie.issues", "Views.views", value.UUID(e.project)).([]any)); n != 1 {
		t.Fatalf("ada sees %d views", n)
	}

	// The team's workflow reaches its projects.
	custom := []issues.State{{ID: "open", Name: "Open", Category: "unstarted"}, {ID: "closed", Name: "Closed", Category: "completed"}}
	if err := e.set.Set(e.ctx, "magpie", issues.StatesKey, settings.At{Scope: settings.ScopeSpace, Space: e.team},
		issues.StatesValue(custom), false, ada); err != nil {
		t.Fatal(err)
	}
	states := e.must(mo, "magpie.issues", "Issues.states", value.UUID(e.project)).([]any)
	if len(states) != 2 || e.fields("magpie.issues", "WorkflowState", states[0])["id"] != "open" {
		t.Fatalf("the project's states: %v", states)
	}
	if four := e.create(mo, "Use the team's workflow", nil); four["state"] != "open" {
		t.Fatalf("a new issue is in %v", four["state"])
	}

	// Search and mentions find issues by their key.
	res, err := e.ents.Resolve(e.ctx, entities.Viewer{Principal: mo}, []string{issues.KeyURI("ROOK-1")})
	if err != nil || len(res) != 1 || res[0].Title != "Fix the login" {
		t.Fatalf("issue://ROOK-1 resolves to %v (%v)", res, err)
	}

	// Deleting needs manage, and takes the relations along.
	_, err = e.call(mo, "magpie.issues", "Issues.delete", three["id"])
	wantCode(t, "a delete with use only", err, status.PermissionDenied)
	e.must(ada, "magpie.issues", "Issues.delete", three["id"])
	_, err = e.call(mo, "magpie.issues", "Issues.get", it.MustUnion("IssueRef", "key", "ROOK-3"))
	wantCode(t, "a deleted issue", err, status.NotFound)
	one = e.issue(e.must(mo, "magpie.issues", "Issues.get", it.MustUnion("IssueRef", "id", one["id"])))
	if len(one["relations"].([]any)) != 0 {
		t.Fatal("ROOK-1 still blocks a deleted issue")
	}
	if res, _ := e.ents.Resolve(e.ctx, entities.Viewer{Principal: mo}, []string{issues.KeyURI("ROOK-3")}); len(res) != 0 {
		t.Fatal("a deleted issue still resolves")
	}
}

// A watch sends the matching issues, then their changes, and starts over
// when what the watcher may view changes.
func TestIssuesWatch(t *testing.T) {
	e := newIssueEnv(t)
	it := e.it
	e.grant(mo, e.project, api.LevelUse)
	e.create(ada, "Already there", nil)
	f := it.MustStruct("IssueFilter", e.filter(map[string]any{"categories": []any{it.Enum("StateCategory.backlog")}}))
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	cc := e.open(mo, "magpie.issues", "Issues.watch", f)
	next := func() (string, any) {
		t.Helper()
		v, err := cc.Recv(ctx)
		if err != nil {
			t.Fatalf("the watch: %v", err)
		}
		return it.Variant("IssueEvent", v)
	}
	kind, v := next()
	if kind != "snapshot" || len(e.fields("magpie.issues", "IssuePage", v)["issues"].([]any)) != 1 {
		t.Fatalf("first %s %v", kind, v)
	}
	two := e.create(ada, "Made while watched", nil)
	if kind, v := next(); kind != "changed" || e.issue(v)["key"] != "ROOK-2" {
		t.Fatalf("after a create: %s %v", kind, v)
	}
	e.upd(ada, two["id"], map[string]any{"state": "todo"})
	if kind, v := next(); kind != "removed" || v != two["id"] {
		t.Fatalf("after leaving the backlog: %s %v", kind, v)
	}
	if err := e.st.Access().Revoke(e.ctx, issues.SpaceURI(e.project), mo); err != nil {
		t.Fatal(err)
	}
	// The next write wakes the watch, which sees the grant is gone.
	e.create(ada, "Made after the revoke", nil)
	if kind, v := next(); kind != "snapshot" || len(e.fields("magpie.issues", "IssuePage", v)["issues"].([]any)) != 0 {
		t.Fatalf("after the revoke: %s %v", kind, v)
	}
	_ = cc.Cancel(status.Cancelled)
}

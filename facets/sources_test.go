package facets_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/apitest"
	"github.com/aiviarium/rookery/platform/api/vcstest"
	"github.com/aiviarium/rookery/platform/data"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/facets"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/sources"
	"github.com/aiviarium/rookery/platform/store"
)

func TestSourcesImplementsInterface(t *testing.T) {
	src, err := sources.New(sources.Options{Pool: &pgxpool.Pool{}, Platform: apitest.NewFake().Open()})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: apitest.NewFake().Open(), Sources: src,
		Caller: func(context.Context, *session.ServerCall) api.Actor { return api.System }})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		if f.Def.Name != "rookery.sources" {
			continue
		}
		conform.AssertImplements(t, f, interfaces.Sources)
		hs := map[string]session.Handler{}
		for _, s := range f.Def.Services {
			for _, m := range s.Methods {
				hs[s.Name+"."+m.Name] = nil
			}
		}
		if miss := conform.Missing(interfaces.Sources, hs); len(miss) > 0 {
			t.Fatalf("rookery.sources lacks %v", miss)
		}
		return
	}
	t.Fatal("no rookery.sources")
}

// mq is a merge queue plugin's server half, serving no one. It is a test's
// alone, made of statuses, actions and events.
const mq = "plugin:mq"

// sourceEnv serves rookery.sources on a store, and rookery.p.depot.vcs, a fake
// provider not modelled on git, with the repository depot/game. ada is the
// administrator; mo holds use on the project. mq, a plugin acting alone,
// holds nothing until ada grants it.
type sourceEnv struct {
	*env
	st      *store.Store
	src     *sources.Sources
	ents    *entities.Entities
	depot   *vcstest.Fake
	so      *sval.Types
	vt      *sval.Types
	project [16]byte
	hosts   *[]sources.Host
}

func newSourceEnv(t *testing.T) *sourceEnv {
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
	d, err := data.New(data.Options{Pool: st.Pool(), Platform: st, Signals: st})
	if err != nil {
		t.Fatal(err)
	}
	ents, err := entities.New(entities.Options{Pool: st.Pool(), Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	var hosts []sources.Host
	src, err := sources.New(sources.Options{Pool: st.Pool(), Platform: st, Entities: ents, Signals: st, Poll: 5 * time.Second,
		Hosts: func(context.Context) ([]sources.Host, error) { return hosts, nil }})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: st, Data: d, Entities: ents, Sources: src, Caller: testCaller})
	if err != nil {
		t.Fatal(err)
	}
	depot := vcstest.NewFake()
	depot.Create("depot/game", "Game")
	vf, err := depot.Facet("rookery.p.depot.vcs")
	if err != nil {
		t.Fatal(err)
	}
	srv := node.New(node.Options{ID: "rookery"})
	for _, f := range append(fs, vf) {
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
	for _, f := range append(fs, vf) {
		e.types[f.Def.Name] = sval.New(&f.Def)
	}
	e.seen()
	e.must(kit, "rookery.users", "Users.me", nil)
	se := &sourceEnv{env: e, st: st, src: src, ents: ents, depot: depot, so: e.ty("rookery.sources"), vt: e.ty("rookery.p.depot.vcs"), hosts: &hosts}
	project, err := d.CreateSpace(ctx, api.Actor{Principal: ada}, data.NewSpace{Name: "Game", Kind: "project", Key: "GAME"})
	if err != nil {
		t.Fatal(err)
	}
	se.project = project.ID
	if _, err := st.Access().Grant(ctx, api.ResourceGrant{Resource: sources.SpaceURI(project.ID), Principal: mo, Level: api.LevelUse,
		CreatedBy: ada}); err != nil {
		t.Fatal(err)
	}
	return se
}

func (e *sourceEnv) change(v any) map[string]any {
	e.t.Helper()
	return e.fields("rookery.sources", "Change", v)
}

func (e *sourceEnv) target(repo any, kind string, more map[string]any) value.Struct {
	m := map[string]any{"repository": repo, "kind": e.so.Enum("TargetKind." + kind)}
	for k, v := range more {
		m[k] = v
	}
	return e.so.MustStruct("Target", m)
}

// vcs calls the provider.
func (e *sourceEnv) vcs(as, method, typ string, in map[string]any) map[string]any {
	e.t.Helper()
	in["repo"] = "depot/game"
	out := e.must(as, "rookery.p.depot.vcs", method, e.vt.MustStruct(typ, in))
	if out == nil {
		return nil
	}
	return e.fields("rookery.p.depot.vcs", "Revision", out)
}

func TestSources(t *testing.T) {
	e := newSourceEnv(t)
	so := e.so
	reg := func(as string, space any) (any, error) {
		m := map[string]any{"name": "Game", "provider": "rookery.p.depot.vcs", "locator": "depot/game", "description": "The game's depot"}
		if space != nil {
			m["space"] = space
		}
		return e.call(as, "rookery.sources", "Repositories.register", so.MustStruct("RegisterRepository", m))
	}
	_, err := reg(kit, value.UUID(e.project))
	wantCode(t, "kit registering in a space they don't see", err, status.NotFound)
	out, err := reg(mo, value.UUID(e.project))
	if err != nil {
		t.Fatal(err)
	}
	repo := e.fields("rookery.sources", "Repository", out)
	rid := repo["id"]
	_, err = reg(ada, value.UUID(e.project))
	wantCode(t, "registering the same repository again", err, status.AlreadyExists)
	list := func(as string) int {
		return len(e.must(as, "rookery.sources", "Repositories.repositories", so.MustStruct("RepositoryQuery", map[string]any{"spaces": []any{}})).([]any))
	}
	if list(mo) != 1 || list(kit) != 0 {
		t.Fatalf("repositories: mo %d, kit %d", list(mo), list(kit))
	}

	// mo works at the provider, then proposes the change.
	e.depot.Write("depot/game", "README", []byte("A game\n"))
	e.vcs(mo, "WorkingCopy.commit", "Commit", map[string]any{"message": "Start", "paths": []any{}})
	e.must(mo, "rookery.p.depot.vcs", "WorkingCopy.createBranch", e.vt.MustStruct("NewBranch", map[string]any{"repo": "depot/game", "name": "feature", "switch": true}))
	e.depot.Write("depot/game", "level1.map", []byte("####\n"))
	head := e.vcs(mo, "WorkingCopy.commit", "Commit", map[string]any{"message": "Add the first level", "paths": []any{}})

	// The timeline, from the start.
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	watch := e.open(mo, "rookery.sources", "Timeline.watchEvents", so.MustStruct("EventQuery", map[string]any{"repository": rid}))
	var kinds []string
	until := func(kind string) map[string]any {
		t.Helper()
		for {
			v, err := watch.Recv(ctx)
			if err != nil {
				t.Fatalf("the timeline, waiting for %s after %v: %v", kind, kinds, err)
			}
			ev := e.fields("rookery.sources", "Event", v)
			kinds = append(kinds, ev["kind"].(string))
			if ev["kind"] == kind {
				return ev
			}
		}
	}

	ch := e.change(e.must(mo, "rookery.sources", "Changes.createChange", so.MustStruct("CreateChange", map[string]any{
		"repository": rid, "title": "The first level", "description": "Adds **level 1**.", "source": "feature", "target": "main",
		"sourceRevision": head["id"], "reviewers": []any{ada}, "draft": false})))
	if ch["number"] != uint64(1) || ch["state"] != "open" || ch["category"] != so.Enum("ChangeCategory.open") {
		t.Fatalf("the change request: %v", ch)
	}
	cid := ch["id"]
	until("rookery.change.opened")
	page, err := e.st.Notify().List(e.ctx, ada, api.NotifyQuery{Limit: 10})
	if err != nil || len(page.Notifications) != 1 || page.Notifications[0].Kind != sources.TellReview {
		t.Fatalf("ada's notifications: %v, %v", page, err)
	}
	ch = e.change(e.must(ada, "rookery.sources", "Changes.review", so.MustStruct("Review", map[string]any{"change": cid,
		"verdict": so.Enum("Verdict.approved"), "body": "Looks good"})))
	if ch["approvals"] != uint64(1) {
		t.Fatalf("after approving: %v", ch)
	}
	e.must(mo, "rookery.sources", "Changes.comment", so.MustStruct("PostComment", map[string]any{"change": cid, "body": "Thanks",
		"path": "level1.map", "line": uint64(1), "revision": head["id"]}))
	if got := e.must(mo, "rookery.sources", "Changes.comments", cid).([]any); len(got) != 2 {
		t.Fatalf("comments: %v", got)
	}
	_, err = e.call(kit, "rookery.sources", "Changes.change", cid)
	wantCode(t, "kit reading the change request", err, status.NotFound)

	// A plugin acting alone holds only what it was granted.
	onChange := e.target(rid, "change", map[string]any{"change": cid})
	queued := so.MustStruct("PostStatus", map[string]any{"target": onChange, "name": "queue", "state": so.Enum("StatusState.pending"),
		"summary": "Waiting"})
	_, err = e.call(mq, "rookery.sources", "Repositories.repository", rid)
	wantCode(t, "an ungranted plugin reading the repository", err, status.NotFound)
	_, err = e.call(mq, "rookery.sources", "Statuses.postStatus", queued)
	wantCode(t, "an ungranted plugin posting a status", err, status.NotFound)
	if list(mq) != 0 {
		t.Fatal("an ungranted plugin lists the repository")
	}
	at := e.ty("rookery.access")
	grant := func(l string) (any, error) {
		return e.call(mo, "rookery.access", "Access.grant", at.MustStruct("GrantRequest", map[string]any{
			"resource": sources.SpaceURI(e.project), "principal": mq, "level": at.Enum("Level." + l)}))
	}
	_, err = grant("use")
	wantCode(t, "mo granting the plugin without manage", err, status.PermissionDenied)
	if _, err := e.call(ada, "rookery.access", "Access.grant", at.MustStruct("GrantRequest", map[string]any{
		"resource": sources.SpaceURI(e.project), "principal": mq, "level": at.Enum("Level.use")})); err != nil {
		t.Fatal(err)
	}
	if list(mq) != 1 {
		t.Fatal("a granted plugin doesn't list the repository")
	}

	// The merge queue offers an action on open change requests.
	declare := so.MustStruct("DeclareAction", map[string]any{"id": "enqueue", "label": "Add to merge queue",
		"appliesTo": []any{so.Enum("TargetKind.change")}, "repositories": []any{}, "categories": []any{so.Enum("ChangeCategory.open")},
		"abilities": []any{"merge"}, "group": "Queue", "form": []any{so.MustStruct("FormField", map[string]any{"name": "priority",
			"label": "Priority", "kind": so.Enum("FieldKind.choice"), "required": true, "choices": []any{"normal", "high"},
			"default": text(so, "normal")})}})
	_, err = e.call(mo, "rookery.sources", "Actions.declareAction", declare)
	wantCode(t, "a person declaring an action", err, status.PermissionDenied)
	e.must(mq, "rookery.sources", "Actions.declareAction", declare)
	acts := e.must(mo, "rookery.sources", "Actions.actions", onChange).([]any)
	if len(acts) != 1 || e.fields("rookery.sources", "Action", acts[0])["namespace"] != "mq" {
		t.Fatalf("the actions on the change request: %v", acts)
	}
	if got := e.must(mo, "rookery.sources", "Actions.actions", e.target(rid, "repository", nil)).([]any); len(got) != 0 {
		t.Fatalf("the actions on the repository: %v", got)
	}

	// mo runs it; the queue hears of it and does its work.
	runs := e.open(mq, "rookery.sources", "Actions.invocations", nil)
	invoke := func(input map[string]any) (any, error) {
		vals := map[string]any{}
		for k, v := range input {
			vals[k] = text(so, v.(string))
		}
		return e.call(mo, "rookery.sources", "Actions.invoke", so.MustStruct("Invoke", map[string]any{"namespace": "mq", "action": "enqueue",
			"target": onChange, "input": vals}))
	}
	_, err = invoke(map[string]any{"priority": "urgent"})
	wantCode(t, "a choice that isn't one", err, status.InvalidArgument)
	_, err = invoke(map[string]any{"priority": "high", "colour": "red"})
	wantCode(t, "a field the form lacks", err, status.InvalidArgument)
	if _, err := invoke(map[string]any{"priority": "high"}); err != nil {
		t.Fatal(err)
	}
	v, err := runs.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	run := e.fields("rookery.sources", "Invocation", v)
	if run["action"] != "enqueue" || run["by"] != mo {
		t.Fatalf("the run the queue heard: %v", run)
	}
	until("rookery.action.invoked")

	status_ := func(state, summary string) {
		e.must(mq, "rookery.sources", "Statuses.postStatus", so.MustStruct("PostStatus", map[string]any{"target": onChange, "name": "queue",
			"state": so.Enum("StatusState." + state), "summary": summary}))
	}
	e.must(mq, "rookery.sources", "Statuses.postStatus", queued)
	status_("neutral", "Position 1 of 1")
	until("rookery.status")
	e.must(mq, "rookery.sources", "Timeline.appendEvent", so.MustStruct("AppendEvent", map[string]any{"target": onChange,
		"kind": "queue.entered", "summary": "Entered the merge queue at position 1"}))
	until("queue.entered")
	// A plugin moves a change request along, but doesn't rewrite it.
	_, err = e.call(mq, "rookery.sources", "Changes.updateChange", so.MustStruct("UpdateChange", map[string]any{"id": cid, "title": "Mine now"}))
	wantCode(t, "the queue retitling the change request", err, status.PermissionDenied)
	merged := e.vcs(mq, "WorkingCopy.merge", "Merge", map[string]any{"source": "feature", "target": "main"})
	ch = e.change(e.must(mq, "rookery.sources", "Changes.updateChange", so.MustStruct("UpdateChange", map[string]any{"id": cid,
		"state": "merged", "category": so.Enum("ChangeCategory.merged"), "mergedRevision": merged["id"]})))
	if ch["closedAt"] == nil || ch["mergedRevision"] != merged["id"] {
		t.Fatalf("the merged change request: %v", ch)
	}
	until("rookery.change.updated")
	status_("success", "Merged")
	e.must(mq, "rookery.sources", "Actions.resolve", so.MustStruct("Resolve", map[string]any{"invocation": run["id"], "succeeded": true,
		"message": "Merged as " + merged["label"].(string)}))
	until("rookery.action.resolved")
	_ = runs.Cancel(status.Cancelled)
	_, err = e.call(mq, "rookery.sources", "Actions.resolve", so.MustStruct("Resolve", map[string]any{"invocation": run["id"], "succeeded": false}))
	wantCode(t, "answering a run twice", err, status.FailedPrecondition)

	// A run is read by its id, by whoever may view its repository.
	again := e.fields("rookery.sources", "Invocation", e.must(mo, "rookery.sources", "Actions.get", run["id"]))
	if again["id"] != run["id"] || again["state"] != so.Enum("InvocationState.succeeded") || again["by"] != mo {
		t.Fatalf("the run by its id: %v", again)
	}
	_, err = e.call(mo, "rookery.sources", "Actions.get", value.UUID{1})
	wantCode(t, "a run that doesn't exist", err, status.NotFound)
	_, err = e.call(kit, "rookery.sources", "Actions.get", run["id"])
	wantCode(t, "a person who can't view the repository reading its run", err, status.NotFound)

	sts := e.must(mo, "rookery.sources", "Statuses.statuses", onChange).([]any)
	if len(sts) != 1 {
		t.Fatalf("statuses: %v", sts)
	}
	if st := e.fields("rookery.sources", "Status", sts[0]); st["namespace"] != "mq" || st["state"] != so.Enum("StatusState.success") {
		t.Fatalf("the queue's status: %v", st)
	}
	if got := e.must(mo, "rookery.sources", "Actions.actions", onChange).([]any); len(got) != 0 {
		t.Fatalf("actions on a merged change request: %v", got)
	}
	evs := e.fields("rookery.sources", "EventPage", e.must(mo, "rookery.sources", "Timeline.events",
		so.MustStruct("EventQuery", map[string]any{"repository": rid, "change": cid})))
	var got []string
	for _, x := range sval.List(evs, "events") {
		got = append(got, e.fields("rookery.sources", "Event", x)["kind"].(string))
	}
	want := []string{"rookery.change.opened", "rookery.change.reviewed", "rookery.change.commented", "rookery.action.invoked", "rookery.status",
		"rookery.status", "queue.entered", "rookery.change.updated", "rookery.status", "rookery.action.resolved"}
	if !slices.Equal(got, want) {
		t.Fatalf("the change request's timeline:\n got %v\nwant %v", got, want)
	}
	_ = watch.Cancel(status.Cancelled)
	_, err = e.call(mq, "rookery.sources", "Timeline.appendEvent", so.MustStruct("AppendEvent", map[string]any{"target": onChange,
		"kind": "rookery.change.merged", "summary": "Pretending"}))
	wantCode(t, "a plugin's event of Rookery's kind", err, status.InvalidArgument)

	// A mirror: the same external change request is updated, not made twice.
	mirror := func(title string) map[string]any {
		return e.change(e.must(mq, "rookery.sources", "Changes.createChange", so.MustStruct("CreateChange", map[string]any{
			"repository": rid, "title": title, "source": "fix", "target": "main", "reviewers": []any{}, "draft": false,
			"external": so.MustStruct("External", map[string]any{"system": "elsewhere", "id": "42"})})))
	}
	m1, m2 := mirror("Fix the jump"), mirror("Fix the double jump")
	if m1["id"] != m2["id"] || m2["title"] != "Fix the double jump" || m2["number"] != uint64(2) {
		t.Fatalf("the mirror: %v then %v", m1, m2)
	}
	open := e.fields("rookery.sources", "ChangePage", e.must(mo, "rookery.sources", "Changes.changes", so.MustStruct("ChangeQuery",
		map[string]any{"repository": rid, "categories": []any{so.Enum("ChangeCategory.open")}})))
	if l := sval.List(open, "changes"); len(l) != 1 || e.change(l[0])["id"] != m1["id"] {
		t.Fatalf("the open change requests: %v", open)
	}
	byMo := e.fields("rookery.sources", "ChangePage", e.must(mo, "rookery.sources", "Changes.changes", so.MustStruct("ChangeQuery",
		map[string]any{"repository": rid, "categories": []any{}, "author": mo, "limit": uint64(1)})))
	if l := sval.List(byMo, "changes"); len(l) != 1 || byMo["next"] != nil {
		t.Fatalf("mo's change requests: %v", byMo)
	}

	// Search finds the change request for who may view the repository.
	search := func(as string) int {
		res, err := e.ents.Search(e.ctx, entities.Viewer{Principal: as}, entities.Search{Text: "level", Schemes: []string{"change"}})
		if err != nil {
			t.Fatal(err)
		}
		return len(res.Hits)
	}
	if search(mo) != 1 || search(kit) != 0 {
		t.Fatalf("search: mo %d, kit %d", search(mo), search(kit))
	}

	_, err = e.call(mo, "rookery.sources", "Repositories.removeRepository", rid)
	wantCode(t, "mo removing the repository", err, status.PermissionDenied)
	e.must(ada, "rookery.sources", "Repositories.removeRepository", rid)
	e.must(ada, "rookery.sources", "Repositories.removeRepository", rid)
	_, err = e.call(mo, "rookery.sources", "Repositories.repository", rid)
	wantCode(t, "the removed repository", err, status.NotFound)
	if search(mo) != 0 {
		t.Fatal("a removed repository's change requests are still found")
	}
}

func TestSpaceSources(t *testing.T) {
	e := newSourceEnv(t)
	so := e.so
	sp := value.UUID(e.project)
	// jo views the project and may not use its host.
	const jo = "user:jo"
	e.must(jo, "rookery.users", "Users.me", nil)
	if _, err := e.st.Access().Grant(e.ctx, api.ResourceGrant{Resource: sources.SpaceURI(e.project), Principal: jo, Level: api.LevelView,
		CreatedBy: ada}); err != nil {
		t.Fatal(err)
	}
	list := func(as string) []map[string]any {
		t.Helper()
		var out []map[string]any
		for _, x := range e.must(as, "rookery.sources", "Spaces.sources", sp).([]any) {
			out = append(out, e.fields("rookery.sources", "Source", x))
		}
		return out
	}
	// names are the list as a person reads it: the label, else the
	// source's own name, else nothing to tell.
	names := func(as string) []string {
		var out []string
		for _, x := range list(as) {
			switch {
			case x["label"] != nil:
				out = append(out, x["label"].(string))
			case x["title"] != nil:
				out = append(out, x["title"].(string))
			default:
				out = append(out, "?")
			}
		}
		return out
	}
	add := func(as string, m map[string]any) (map[string]any, error) {
		m["space"] = sp
		out, err := e.call(as, "rookery.sources", "Spaces.addSource", so.MustStruct("AddSource", m))
		if err != nil {
			return nil, err
		}
		return e.fields("rookery.sources", "Source", out), nil
	}
	kind := func(k string) any { return so.Enum("SourceKind." + k) }
	// hidden holds that a source shows nothing of what it is.
	hidden := func(what string, x map[string]any) {
		t.Helper()
		for _, k := range []string{"title", "repository", "host", "node", "path", "uri"} {
			if x[k] != nil {
				t.Fatalf("%s shows its %s: %v", what, k, x)
			}
		}
		if x["visible"] != false {
			t.Fatalf("%s is visible: %v", what, x)
		}
	}

	// A repository registered in the project is one of its sources.
	repo := e.fields("rookery.sources", "Repository", e.must(mo, "rookery.sources", "Repositories.register", so.MustStruct("RegisterRepository",
		map[string]any{"name": "Game", "space": sp, "provider": "rookery.p.depot.vcs", "locator": "depot/game"})))
	if got := list(mo); len(got) != 1 || got[0]["repository"] != repo["id"] || got[0]["title"] != "Game" || got[0]["label"] != nil ||
		got[0]["visible"] != true {
		t.Fatalf("the project's sources after registering: %v", got)
	}
	_, err := add(mo, map[string]any{"kind": kind("repository"), "repository": repo["id"]})
	wantCode(t, "the same repository twice", err, status.AlreadyExists)
	_, err = e.call(kit, "rookery.sources", "Spaces.sources", sp)
	wantCode(t, "kit reading a project they can't see", err, status.NotFound)

	// A folder needs use on its host, as the host's file methods do.
	host := sources.Host{ID: [16]byte{7}, Name: "studio"}
	*e.hosts = append(*e.hosts, host)
	folder := map[string]any{"kind": kind("folder"), "host": value.UUID(host.ID), "path": "/srv/clients/harbour"}
	_, err = add(mo, folder)
	wantCode(t, "a folder on a host mo can't see", err, status.NotFound)
	grantHost := func(l api.Level) {
		if _, err := e.st.Access().Grant(e.ctx, api.ResourceGrant{Resource: "host://" + hex.EncodeToString(host.ID[:]), Principal: mo,
			Level: l, CreatedBy: ada}); err != nil {
			t.Fatal(err)
		}
	}
	// A host is a provider to register repositories with where the person may use it.
	providers := func(as string) []map[string]any {
		var out []map[string]any
		for _, p := range e.must(as, "rookery.sources", "Repositories.providers", nil).([]any) {
			out = append(out, e.fields("rookery.sources", "Provider", p))
		}
		return out
	}
	if got := providers(mo); len(got) != 0 {
		t.Fatalf("the providers mo may use before any grant: %v", got)
	}
	grantHost(api.LevelView)
	_, err = add(mo, folder)
	wantCode(t, "a folder on a host mo only views", err, status.PermissionDenied)
	if got := providers(mo); len(got) != 0 {
		t.Fatalf("the providers mo may use with view on the host: %v", got)
	}
	grantHost(api.LevelUse)
	if got := providers(mo); len(got) != 1 || got[0]["id"] != "host."+hex.EncodeToString(host.ID[:])+".vcs" || got[0]["label"] != "studio" ||
		got[0]["locator"] != "Folder" {
		t.Fatalf("the providers mo may use: %v", got)
	}
	f, err := add(mo, folder)
	if err != nil {
		t.Fatal(err)
	}
	if f["label"] != nil || f["node"] != "host."+hex.EncodeToString(host.ID[:]) || f["title"] != "studio:/srv/clients/harbour" {
		t.Fatalf("the folder: %v", f)
	}
	_, err = add(mo, map[string]any{"kind": kind("folder"), "host": value.UUID(host.ID), "path": "srv/../etc"})
	wantCode(t, "a relative path", err, status.InvalidArgument)
	_, err = add(mo, map[string]any{"kind": kind("folder"), "path": "/srv"})
	wantCode(t, "a folder with no host", err, status.InvalidArgument)
	// jo sees there is a folder, and not which.
	got := list(jo)
	if len(got) != 2 || got[0]["title"] != "Game" {
		t.Fatalf("what jo sees: %v", got)
	}
	hidden("the folder to jo", got[1])

	// Documents are entities the caller may view.
	if _, err := e.ents.Register(e.ctx, "notes", entities.Record{URI: "notes://design", Title: "Design notes", Space: &e.project}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ents.Register(e.ctx, "notes", entities.Record{URI: "notes://budget", Title: "Budget", Private: true, Owner: ada}); err != nil {
		t.Fatal(err)
	}
	if _, err := add(mo, map[string]any{"kind": kind("document"), "uri": "notes://design", "label": "Design"}); err != nil {
		t.Fatal(err)
	}
	_, err = add(mo, map[string]any{"kind": kind("document"), "uri": "notes://budget"})
	wantCode(t, "a document mo can't see", err, status.NotFound)
	if _, err := add(ada, map[string]any{"kind": kind("document"), "uri": "notes://budget"}); err != nil {
		t.Fatal(err)
	}
	got = list(mo)
	if len(got) != 4 || got[3]["label"] != nil {
		t.Fatalf("what mo sees of ada's document: %v", got)
	}
	hidden("ada's document to mo", got[3])
	if l := list(ada); l[3]["visible"] != true || l[3]["title"] != "Budget" || l[3]["uri"] != "notes://budget" {
		t.Fatalf("what ada sees of her document: %v", l[3])
	}

	// People order and label the list; a label is the space's, for all
	// who view it.
	moved := e.fields("rookery.sources", "Source", e.must(mo, "rookery.sources", "Spaces.updateSource", so.MustStruct("UpdateSource",
		map[string]any{"id": f["id"], "label": "Art", "position": uint64(0)})))
	if moved["label"] != "Art" {
		t.Fatalf("the moved folder: %v", moved)
	}
	if got := names(mo); !slices.Equal(got, []string{"Art", "Game", "Design", "?"}) {
		t.Fatalf("the order after moving: %v", got)
	}
	if got := list(jo); got[0]["label"] != "Art" {
		t.Fatalf("the folder's label to jo: %v", got[0])
	} else {
		hidden("the labelled folder to jo", got[0])
	}
	e.must(mo, "rookery.sources", "Spaces.updateSource", so.MustStruct("UpdateSource", map[string]any{"id": f["id"], "position": uint64(99)}))
	if got := names(mo); !slices.Equal(got, []string{"Game", "Design", "?", "Art"}) {
		t.Fatalf("the order after moving to the end: %v", got)
	}
	e.must(mo, "rookery.sources", "Spaces.updateSource", so.MustStruct("UpdateSource", map[string]any{"id": f["id"], "label": ""}))
	if got := names(mo); got[3] != "studio:/srv/clients/harbour" {
		t.Fatalf("the folder after taking its label away: %v", got)
	}
	_, err = e.call(jo, "rookery.sources", "Spaces.updateSource", so.MustStruct("UpdateSource", map[string]any{"id": f["id"], "label": "Mine"}))
	wantCode(t, "jo relabelling with view only", err, status.PermissionDenied)
	_, err = e.call(kit, "rookery.sources", "Spaces.updateSource", so.MustStruct("UpdateSource", map[string]any{"id": f["id"], "label": "Mine"}))
	wantCode(t, "kit relabelling", err, status.NotFound)

	// Taking sources away.
	e.must(mo, "rookery.sources", "Spaces.removeSource", f["id"])
	e.must(mo, "rookery.sources", "Spaces.removeSource", f["id"])
	e.must(ada, "rookery.sources", "Repositories.removeRepository", repo["id"])
	if got := names(mo); !slices.Equal(got, []string{"Design", "?"}) {
		t.Fatalf("the sources after removing a folder and the repository: %v", got)
	}
}

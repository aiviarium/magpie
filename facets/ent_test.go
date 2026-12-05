package facets_test

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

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
	"github.com/aiviarium/rookery/platform/schedules"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/store"
)

// newEntEnv serves rookery.entities and rookery.schedules over a store.
func newEntEnv(t *testing.T) (*env, *store.Store) {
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
	en, err := entities.New(entities.Options{Pool: st.Pool(), Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	sc, err := schedules.Open(schedules.Options{Pool: st.Pool(), Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	d := facets.Deps{Platform: st, Entities: en, Schedules: sc, Caller: testCaller}
	fs, err := facets.Build(d)
	if err != nil {
		t.Fatal(err)
	}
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
	return e, st
}

const (
	notesFor  = "plugin:notes@user:mo@login.example.test"
	notesSelf = "plugin:notes"
	tasksSelf = "plugin:tasks"
)

func TestEntitiesFacet(t *testing.T) {
	e, st := newEntEnv(t)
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
	e, st := newEntEnv(t)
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
		m := map[string]any{"kind": moNS + ".tick", "params": map[string]any{}}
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

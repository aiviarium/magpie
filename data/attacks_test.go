package data

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiviarium/rookery/platform/api"
)

// Attacks from the review of the Rust data layer
// (rust-final:crates/rookery-data/tests/review_attacks.rs), as they apply here.

// A plugin reads another plugin's rows through include, its caller
// being an administrator.
func TestAttackIncludeAcrossPlugins(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	if err := e.d.Install(ctx, "spy", manifestOf(`[{"name": "links", "fields": [{"name": "to", "type": "ref", "to": "task"}]}]`), InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	secret := e.insert(t, e.ann, api.Values{"title": "secret"})
	spyForRoot := api.Actor{Plugin: "spy", Principal: "user:root"}
	links := Ref{"spy", "links"}
	if _, err := e.d.Insert(ctx, spyForRoot, Insert{Collection: links, Space: &e.space, Values: api.Values{"to": "task://" + SpaceURI(secret.ID)[len("space://"):]}}, ""); err != nil {
		t.Fatal(err)
	}
	p, err := e.d.Find(ctx, spyForRoot, Query{Collection: links, Include: []string{"to"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rows) != 1 || len(p.Included) != 0 {
		t.Fatalf("the spy plugin included %+v", p.Included)
	}
	_, err = e.d.Find(ctx, spyForRoot, Query{Collection: e.tasksRef})
	is(t, err, api.ErrDenied, "a direct read of another plugin's rows")
	// The administrator, calling themself, includes them.
	p, err = e.d.Find(ctx, e.root, Query{Collection: links, Include: []string{"to"}})
	if err != nil || len(p.Included) != 1 {
		t.Fatalf("the administrator's include: %+v %v", p.Included, err)
	}
}

// A member removed from a space keeps receiving its changes.
func TestAttackLiveAfterRevocation(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	e.insert(t, e.ann, api.Values{"title": "shared"})
	if _, err := e.st.Access().Grant(ctx, api.ResourceGrant{Resource: SpaceURI(e.space), Principal: "user:bob", Level: api.LevelView}); err != nil {
		t.Fatal(err)
	}
	events := make(chan LiveEvent, 16)
	go func() {
		_ = e.d.Live(ctx, e.bob, Query{Collection: e.tasksRef}, func(ev LiveEvent) error {
			events <- ev
			return nil
		})
	}()
	next := func() LiveEvent {
		t.Helper()
		select {
		case ev := <-events:
			return ev
		case <-ctx.Done():
			t.Fatal("no live event")
		}
		return LiveEvent{}
	}
	if ev := next(); ev.Page == nil || len(ev.Page.Rows) != 1 {
		t.Fatalf("bob's first page %+v", ev)
	}
	if err := e.st.Access().Revoke(ctx, SpaceURI(e.space), "user:bob"); err != nil {
		t.Fatal(err)
	}
	if ev := next(); ev.Reset == nil {
		t.Fatalf("no reset after the revocation: %+v", ev)
	}
	if ev := next(); ev.Page == nil || len(ev.Page.Rows) != 0 {
		t.Fatalf("the page after the revocation %+v", ev)
	}
	e.insert(t, e.ann, api.Values{"title": "after"})
	select {
	case ev := <-events:
		t.Fatalf("bob got %+v", ev)
	case <-time.After(400 * time.Millisecond):
	}
}

// Live with a cursor does not skip the checks of the first read.
func TestAttackLiveChecksLikeFind(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	err := e.d.Live(ctx, e.ann, Query{Collection: Ref{"tasks", "secrets"}, After: "100"}, func(LiveEvent) error { return nil })
	is(t, err, api.ErrDenied, "live on an administrators' collection")
	err = e.d.Live(ctx, api.Actor{Plugin: "other"}, Query{Collection: e.tasksRef, After: "1"}, func(LiveEvent) error { return nil })
	is(t, err, api.ErrDenied, "live on another plugin's collection")
	// The feed is only the namespace's own.
	err = e.d.Changes(ctx, api.Actor{Plugin: "other"}, []Ref{e.tasksRef}, nil, func(FeedEvent) error { return nil })
	is(t, err, api.ErrDenied, "another plugin's feed")
}

// Values that try to escape their column.
func TestAttackInjection(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	r := e.insert(t, e.ann, api.Values{"title": "x'); DROP TABLE p_tasks.tasks; --", "meta": map[string]any{"'": "\"; --"}})
	p, err := e.d.Find(ctx, e.ann, Query{Collection: e.tasksRef, Where: map[string]any{"title": "x'); DROP TABLE p_tasks.tasks; --"},
		Search: "drop & table | !x"})
	if err != nil || len(p.Rows) != 1 || p.Rows[0].ID != r.ID {
		t.Fatalf("%+v %v", p.Rows, err)
	}
	for _, field := range []string{`title" = '' OR TRUE --`, "spaceId; --"} {
		if _, err := e.d.Find(ctx, e.ann, Query{Collection: e.tasksRef, Where: map[string]any{field: "x"}}); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%q: %v", field, err)
		}
		if _, err := e.d.Find(ctx, e.ann, Query{Collection: e.tasksRef, OrderBy: []Order{{Field: field}}}); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("order by %q: %v", field, err)
		}
	}
	if _, err := e.d.Find(ctx, e.ann, Query{Collection: e.tasksRef, After: "1; DROP"}); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("a bad cursor: %v", err)
	}
	if _, err := e.d.Find(ctx, e.ann, Query{Collection: Ref{"tasks", `tasks"; --`}}); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("a bad collection: %v", err)
	}
	if _, err := e.d.Insert(ctx, e.ann, Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "nul\x00"}}, ""); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("a NUL: %v", err)
	}
}

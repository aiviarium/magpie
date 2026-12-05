package data

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiviarium/magpie/data"

	"github.com/aiviarium/magpie/api"
)

// Attacks on the data layer from a security review.

// An app's node, which holds every row of its own namespace, reads
// another app's rows through include.
func TestAttackIncludeAcrossApps(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	if err := e.d.Install(ctx, "spy", manifestOf(`[{"name": "links", "fields": [{"name": "to", "type": "ref", "to": "task"}]}]`)); err != nil {
		t.Fatal(err)
	}
	secret := e.insert(t, e.ann, api.Values{"title": "secret"})
	spy := api.Actor{Principal: "node:spy"}
	links := data.Ref{Namespace: "spy", Name: "links"}
	if _, err := e.d.Insert(ctx, spy, data.Insert{Collection: links, Space: &e.space, Values: api.Values{"to": "task://" + SpaceURI(secret.ID)[len("space://"):]}}, ""); err != nil {
		t.Fatal(err)
	}
	p, err := e.d.Find(ctx, spy, data.Query{Collection: links, Include: []string{"to"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rows) != 1 || len(p.Included) != 0 {
		t.Fatalf("the spy app included %+v", p.Included)
	}
	if p, err := e.d.Find(ctx, spy, data.Query{Collection: e.tasksRef}); err != nil || len(p.Rows) != 0 {
		t.Fatalf("a direct read of another app's rows: %+v %v", p.Rows, err)
	}
	// The administrator, calling themself, includes them.
	p, err = e.d.Find(ctx, e.root, data.Query{Collection: links, Include: []string{"to"}})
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
	events := make(chan data.LiveEvent, 16)
	go func() {
		_ = e.d.Live(ctx, e.bob, data.Query{Collection: e.tasksRef}, func(ev data.LiveEvent) error {
			events <- ev
			return nil
		})
	}()
	next := func() data.LiveEvent {
		t.Helper()
		select {
		case ev := <-events:
			return ev
		case <-ctx.Done():
			t.Fatal("no live event")
		}
		return data.LiveEvent{}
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
	err := e.d.Live(ctx, e.ann, data.Query{Collection: data.Ref{Namespace: "tasks", Name: "secrets"}, After: "100"}, func(data.LiveEvent) error { return nil })
	is(t, err, api.ErrDenied, "live on an administrators' collection")
	// The feed is only the namespace's own.
	err = e.d.Changes(ctx, api.Actor{Principal: "node:other"}, []data.Ref{e.tasksRef}, nil, func(data.FeedEvent) error { return nil })
	is(t, err, api.ErrDenied, "another app's feed")
}

// Values that try to escape their column.
func TestAttackInjection(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	r := e.insert(t, e.ann, api.Values{"title": "x'); DROP TABLE p_tasks.tasks; --", "meta": map[string]any{"'": "\"; --"}})
	p, err := e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, Where: map[string]any{"title": "x'); DROP TABLE p_tasks.tasks; --"},
		Search: "drop & table | !x"})
	if err != nil || len(p.Rows) != 1 || p.Rows[0].ID != r.ID {
		t.Fatalf("%+v %v", p.Rows, err)
	}
	for _, field := range []string{`title" = '' OR TRUE --`, "spaceId; --"} {
		if _, err := e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, Where: map[string]any{field: "x"}}); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%q: %v", field, err)
		}
		if _, err := e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, OrderBy: []data.Order{{Field: field}}}); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("order by %q: %v", field, err)
		}
	}
	if _, err := e.d.Find(ctx, e.ann, data.Query{Collection: e.tasksRef, After: "1; DROP"}); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("a bad cursor: %v", err)
	}
	if _, err := e.d.Find(ctx, e.ann, data.Query{Collection: data.Ref{Namespace: "tasks", Name: `tasks"; --`}}); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("a bad collection: %v", err)
	}
	if _, err := e.d.Insert(ctx, e.ann, data.Insert{Collection: e.tasksRef, Space: &e.space, Values: api.Values{"title": "nul\x00"}}, ""); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("a NUL: %v", err)
	}
}

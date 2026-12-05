package main

import (
	"context"
	"crypto/rand"
	"log/slog"
	"testing"
	"time"

	pgentities "github.com/aiviarium/magpie/pg/entities"
	pgsources "github.com/aiviarium/magpie/pg/sources"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/entities"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/sources"
)

func TestDemoWithoutPostgresIsQuiet(t *testing.T) {
	if err := startDemo(context.Background(), nil, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
}

func TestDemoAnswer(t *testing.T) {
	for _, c := range []struct {
		input  api.Values
		passed bool
		want   string
	}{
		{api.Values{}, true, "The demo check passed"},
		{api.Values{"outcome": "pass", "note": "all green"}, true, "The demo check passed: all green"},
		{api.Values{"outcome": "fail", "note": "a red light"}, false, "The demo check failed: a red light"},
	} {
		passed, got := demoAnswer(sources.Invocation{Input: c.input})
		if passed != c.passed || got != c.want {
			t.Errorf("answer to %v = %v, %q; want %v, %q", c.input, passed, got, c.passed, c.want)
		}
	}
}

// A person runs the demo's action on a change request and the run is
// answered, whichever outcome they asked for.
func TestDemoAnswersRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	kb := make([]byte, 32)
	_, _ = rand.Read(kb)
	key, _ := seal.NewKey(kb)
	st, err := store.Open(ctx, store.Options{URL: pgtest.URL(t), Key: key})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ents, err := entities.New(entities.Options{Storage: pgentities.Storage{Pool: st.Pool()}, Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	src, err := pgsources.New(pgsources.Options{Pool: st.Pool(), Platform: st, Entities: ents, Signals: st, Poll: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := src.Register(ctx, sources.NewRepository{Name: "Studio", Provider: "acme.p.depot.vcs", Locator: "depot/studio", By: ownerPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	change, _, err := src.CreateChange(ctx, sources.NewChange{Repository: repo.ID, Title: "Plan the orchard", Source: "orchard", Target: "main",
		External: &sources.External{System: "depot", ID: "1"}, By: ownerPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	target := sources.Target{Repository: repo.ID, Kind: sources.TargetChange, Change: &change.ID}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	if err := startDemo(runCtx, src, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	offered, err := src.Actions(ctx, target)
	if err != nil || len(offered) != 1 || offered[0].Namespace != demoNamespace || offered[0].ID != demoAction {
		t.Fatalf("actions on the change request = %v, %v; want the demo's", offered, err)
	}
	repoTarget := sources.Target{Repository: repo.ID, Kind: sources.TargetRepository}
	if got, err := src.Actions(ctx, repoTarget); err != nil || len(got) != 0 {
		t.Fatalf("actions on the repository = %v, %v; want none", got, err)
	}

	for _, c := range []struct{ outcome, state, message string }{
		{"pass", sources.RunSucceeded, "The demo check passed: all green"},
		{"fail", sources.RunFailed, "The demo check failed: all green"},
	} {
		run, err := src.Invoke(ctx, demoNamespace, demoAction, target, api.Values{"outcome": c.outcome, "note": "all green"}, ownerPrincipal)
		if err != nil {
			t.Fatal(err)
		}
		if run.State != sources.RunPending {
			t.Fatalf("the run starts %s; want pending", run.State)
		}
		deadline := time.Now().Add(15 * time.Second)
		for run.State == sources.RunPending {
			if time.Now().After(deadline) {
				t.Fatalf("the %s run was not answered within 15 s", c.outcome)
			}
			time.Sleep(50 * time.Millisecond)
			if run, err = src.Invocation(ctx, run.ID); err != nil {
				t.Fatal(err)
			}
		}
		if run.State != c.state || run.Message != c.message || run.ResolvedAt == nil {
			t.Fatalf("the %s run = %s, %q; want %s, %q", c.outcome, run.State, run.Message, c.state, c.message)
		}
	}

	// The form is held to: a choice that isn't one is refused.
	if _, err := src.Invoke(ctx, demoNamespace, demoAction, target, api.Values{"outcome": "maybe"}, ownerPrincipal); err == nil {
		t.Fatal("a run with an outcome the form lacks was accepted")
	}
}

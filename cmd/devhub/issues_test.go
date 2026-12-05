package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"testing"
	"time"

	pgsettings "github.com/aiviarium/magpie/pg/settings"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/issues"
	pgdata "github.com/aiviarium/magpie/pg/data"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/settings"
)

func TestSeedIssuesWithoutPostgresIsQuiet(t *testing.T) {
	if err := seedIssues(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestSeedProject(t *testing.T) {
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
	d, err := pgdata.New(pgdata.Options{Pool: st.Pool(), Platform: st, Signals: st})
	if err != nil {
		t.Fatal(err)
	}
	set, err := settings.New(settings.Options{Storage: pgsettings.Storage{Pool: st.Pool()}, Key: key, Builtin: []settings.Declaration{issues.Setting}})
	if err != nil {
		t.Fatal(err)
	}
	is, err := issues.New(issues.Options{Pool: st.Pool(), Platform: st, Settings: set})
	if err != nil {
		t.Fatal(err)
	}
	if err := seedProject(ctx, d, is); err != nil {
		t.Fatal(err)
	}

	keyed, err := is.KeyedSpaces(ctx)
	if err != nil || len(keyed) != 1 {
		t.Fatalf("keyed spaces = %v, %v; want one", keyed, err)
	}
	space, err := is.SpaceOf(ctx, keyed[0])
	if err != nil || space.Key != seedProjectKey {
		t.Fatalf("space = %+v, %v; want key %s", space, err, seedProjectKey)
	}
	var (
		states    = map[string]bool{}
		assigned  bool
		parents   int
		relations int
	)
	for n := int64(1); ; n++ {
		i, err := is.ByKey(ctx, fmt.Sprintf("%s-%d", seedProjectKey, n))
		if err != nil {
			break
		}
		states[i.State] = true
		assigned = assigned || slices.Contains(i.Assignees, ownerPrincipal)
		if i.Parent != nil {
			parents++
		}
		for _, r := range i.Relations {
			if r.Kind == issues.Related {
				relations++
			}
		}
	}
	for _, want := range []string{"backlog", "todo", "in-progress", "done"} {
		if !states[want] {
			t.Errorf("no issue in state %s; states = %v", want, states)
		}
	}
	if !assigned {
		t.Errorf("no issue is assigned to %s", ownerPrincipal)
	}
	if parents != 1 {
		t.Errorf("%d sub-issues, want 1", parents)
	}
	if relations != 2 { // seen from both ends
		t.Errorf("%d related ends, want 2", relations)
	}
	// The owner sees the project, so the console lists it.
	if got, err := d.Spaces(ctx, api.Actor{Principal: ownerPrincipal}); err != nil || !slices.ContainsFunc(got, func(s data.Space) bool { return s.Key == seedProjectKey }) {
		t.Errorf("the owner's spaces = %v, %v; want %s", got, err, seedProjectKey)
	}
}

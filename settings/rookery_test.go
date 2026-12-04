package settings_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/settings"
)

// Clients keep their own values under client.: opaque JSON that Rookery
// declares nothing for, at user, space and member scope.
func TestClientValues(t *testing.T) {
	s, _, ctx := open(t)
	space := [16]byte{3}
	const key = "client.atlas.navigation"
	ada := settings.At{Scope: settings.ScopeUser, Principal: "user:ada"}
	adaIn := settings.At{Scope: settings.ScopeMember, Principal: "user:ada", Space: space}
	shared := settings.At{Scope: settings.ScopeSpace, Space: space}
	get := func(t settings.Target) settings.Resolved {
		r, err := s.Get(ctx, "rookery", key, t)
		if err != nil {
			panic(err)
		}
		return r
	}
	if r := get(settings.Target{Principal: "user:ada"}); r.Value != nil || r.From != "" || !r.Declaration.Client() {
		t.Fatalf("nothing set yet: %+v", r)
	}
	pinned := map[string]any{"pinned": []any{"hosts", "issues"}}
	for _, step := range []struct {
		at settings.At
		v  any
	}{{ada, pinned}, {shared, []any{"board"}}, {adaIn, "folded"}} {
		if err := s.Set(ctx, "rookery", key, step.at, step.v, false, "user:ada"); err != nil {
			t.Fatalf("%s: %v", step.at.Scope, err)
		}
	}
	// Personal over the space's, and the person in the space over both.
	if r := get(settings.Target{Principal: "user:ada"}); r.From != settings.ScopeUser {
		t.Fatalf("ada: %+v", r)
	}
	adaThere := settings.Target{Principal: "user:ada", Space: &space}
	if r := get(adaThere); r.Value != "folded" || r.From != settings.ScopeMember {
		t.Fatalf("ada in the space: %+v", r)
	}
	if r := get(settings.Target{Principal: "user:bo", Space: &space}); r.From != settings.ScopeSpace {
		t.Fatalf("bo in the space sees the shared value: %+v", r)
	}
	// The space's own value is a layer of the chain, for the one reading it.
	found := false
	for _, l := range get(adaThere).Layers {
		found = found || l.At.Scope == settings.ScopeSpace && l.At.Space == space && l.Set
	}
	if !found {
		t.Fatal("no shared layer")
	}
	if ok, err := s.Reset(ctx, "rookery", key, adaIn); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if r := get(adaThere); r.From != settings.ScopeUser {
		t.Fatalf("after the reset: %+v", r)
	}

	for _, bad := range []struct {
		what string
		key  string
		at   settings.At
		v    any
	}{
		{"the default", key, settings.At{Scope: settings.ScopeDefault}, true},
		{"the global value", key, settings.At{Scope: settings.ScopeGlobal}, true},
		{"a machine's", key, settings.At{Scope: settings.ScopeHost, Host: "ab"}, true},
		{"too big", key, ada, strings.Repeat("x", settings.ClientMaxBytes)},
		{"no app", "client.navigation", ada, true},
		{"an empty name", "client.atlas..x", ada, true},
		{"a space in a name", "client.atlas.my home", ada, true},
		{"too long", "client.atlas." + strings.Repeat("k", 200), ada, true},
	} {
		if err := s.Set(ctx, "rookery", bad.key, bad.at, bad.v, false, "user:ada"); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", bad.what, err)
		}
	}
	// Nothing declares them, and they aren't listed.
	if err := s.Declare(ctx, "rookery", []settings.Declaration{{Key: "client.atlas.x", Title: "X", Type: "json"}}); err == nil {
		t.Error("a client's key was declared")
	}
	rs, err := s.List(ctx, "rookery", settings.Target{Principal: "user:ada"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rs {
		if strings.HasPrefix(r.Declaration.Key, settings.ClientPrefix) {
			t.Fatalf("listed: %s", r.Declaration.Key)
		}
	}
	for _, d := range settings.Rookery {
		if strings.HasPrefix(d.Key, settings.ClientPrefix) {
			t.Fatalf("Rookery declares %s", d.Key)
		}
	}
}

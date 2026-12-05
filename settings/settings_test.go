package settings_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/settings"
)

func f64(v float64) *float64 { return &v }

func declared() []settings.Declaration {
	return []settings.Declaration{
		{Key: "notes.fontSize", Title: "Font size", Type: "integer", Default: int64(14), Minimum: f64(8), Maximum: f64(40)},
		{Key: "notes.theme", Title: "Theme", Type: "enum", Enum: []string{"light", "dark"}, Scopes: []settings.Scope{"user"}},
		{Key: "notes.apiToken", Title: "API token", Type: "secret", Scopes: []settings.Scope{"global"}},
		{Key: "notes.wrap", Title: "Wrap lines", Type: "boolean"},
	}
}

func open(t *testing.T) (*settings.Settings, *pgxpool.Pool, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	key, err := seal.ParseKey(seal.Generate())
	if err != nil {
		t.Fatal(err)
	}
	s, err := settings.New(settings.Options{Pool: pool, Key: key,
		Builtin: []settings.Declaration{{Namespace: "rookery", Key: "rookery.motd", Title: "Message of the day", Type: "text", Default: "hello"}}})
	if err != nil {
		t.Fatal(err)
	}
	return s, pool, ctx
}

func TestDeclareChecks(t *testing.T) {
	s, _, ctx := open(t)
	for _, bad := range []settings.Declaration{
		{Key: "other.x", Title: "X", Type: "string"},
		{Key: "notes.x", Title: "X", Type: "colour"},
		{Key: "notes.x", Title: "X", Type: "enum"},
		{Key: "notes.x", Title: "X", Type: "integer", Default: "big"},
		{Key: "notes.x", Title: "X", Type: "string", Scopes: []settings.Scope{"planet"}},
	} {
		if err := s.Declare(ctx, "notes", []settings.Declaration{bad}); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	twice := []settings.Declaration{{Key: "notes.x", Title: "X", Type: "string"}, {Key: "notes.x", Title: "X", Type: "string"}}
	if err := s.Declare(ctx, "notes", twice); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("twice: %v", err)
	}
}

func TestResolve(t *testing.T) {
	s, pool, ctx := open(t)
	if _, err := s.Get(ctx, "notes", "notes.fontSize", settings.Target{}); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("an undeclared namespace: %v", err)
	}
	if err := s.Declare(ctx, "notes", declared()); err != nil {
		t.Fatal(err)
	}
	space := [16]byte{1}
	ada := settings.Target{Principal: "user:ada", Space: &space}
	get := func(t settings.Target) settings.Resolved {
		r, err := s.Get(ctx, "notes", "notes.fontSize", t)
		if err != nil {
			panic(err)
		}
		return r
	}
	if r := get(ada); r.Value != int64(14) || r.From != settings.ScopeDefault {
		t.Fatalf("declared default: %+v", r)
	}
	steps := []struct {
		at settings.At
		v  int64
	}{
		{settings.At{Scope: settings.ScopeDefault}, 15},
		{settings.At{Scope: settings.ScopeGlobal}, 16},
		{settings.At{Scope: settings.ScopeSpace, Space: space}, 17},
		{settings.At{Scope: settings.ScopeUser, Principal: "user:ada"}, 18},
	}
	for _, st := range steps {
		if err := s.Set(ctx, "notes", "notes.fontSize", st.at, st.v, false, "user:root"); err != nil {
			t.Fatal(err)
		}
		if r := get(ada); r.Value != st.v || r.From != st.at.Scope {
			t.Fatalf("after %s: %+v", st.at.Scope, r)
		}
	}
	// Others see what is theirs to see.
	if r := get(settings.Target{Principal: "user:bo"}); r.Value != int64(16) || r.From != settings.ScopeGlobal {
		t.Fatalf("bo: %+v", r)
	}
	// Taking values away lets the next one show through.
	for i := len(steps) - 1; i > 0; i-- {
		if ok, err := s.Reset(ctx, "notes", "notes.fontSize", steps[i].at); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if r := get(ada); r.Value != steps[i-1].v {
			t.Fatalf("after resetting %s: %+v", steps[i].at.Scope, r)
		}
	}
	// Values are checked against the declaration.
	for _, bad := range []struct {
		key string
		at  settings.Scope
		v   api.Value
	}{
		{"notes.fontSize", settings.ScopeGlobal, int64(99)},
		{"notes.fontSize", settings.ScopeGlobal, 14.5},
		{"notes.fontSize", settings.ScopeGlobal, "14"},
		{"notes.theme", settings.ScopeGlobal, "dark"}, // user scope only
		{"notes.theme", settings.ScopeUser, "sepia"},
		{"notes.wrap", settings.ScopeGlobal, "yes"},
	} {
		err := s.Set(ctx, "notes", bad.key, settings.At{Scope: bad.at, Principal: "user:ada"}, bad.v, false, "user:ada")
		if !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s = %v at %s: %v", bad.key, bad.v, bad.at, err)
		}
	}
	if err := s.Set(ctx, "notes", "notes.nope", settings.At{Scope: settings.ScopeGlobal}, "x", false, "u"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("an undeclared key: %v", err)
	}

	// A secret's value never comes back through Get or List, and is
	// sealed at rest.
	if err := s.Set(ctx, "notes", "notes.apiToken", settings.At{Scope: settings.ScopeGlobal}, "tok-123", false, "user:root"); err != nil {
		t.Fatal(err)
	}
	r, err := s.Get(ctx, "notes", "notes.apiToken", ada)
	if err != nil || r.Value != nil || r.From != settings.ScopeGlobal {
		t.Fatalf("a secret: %+v %v", r, err)
	}
	all, err := s.List(ctx, "notes", ada)
	if err != nil || len(all) != 4 {
		t.Fatalf("%v %v", all, err)
	}
	for _, r := range all {
		if r.Declaration.Key == "notes.apiToken" && r.Value != nil {
			t.Fatal("List shows a secret")
		}
	}
	if v, ok, err := s.SecretValue(ctx, "notes", "notes.apiToken", ada); err != nil || !ok || v != "tok-123" {
		t.Fatalf("SecretValue: %q %v %v", v, ok, err)
	}
	var sealed []byte
	if err := pool.QueryRow(ctx, "SELECT sealed FROM rookery.setting_values WHERE key = 'notes.apiToken'").Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("tok-123")) {
		t.Fatal("the secret is not sealed")
	}

	// Forgetting a plugin keeps its values for when it comes back.
	if err := s.Forget(ctx, "notes", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "notes", "notes.fontSize", ada); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("after forgetting: %v", err)
	}
	if err := s.Declare(ctx, "notes", declared()); err != nil {
		t.Fatal(err)
	}
	if r := get(ada); r.Value != int64(15) {
		t.Fatalf("after declaring again: %+v", r)
	}

	// Rookery's own are declared in code.
	if r, err := s.Get(ctx, "rookery", "rookery.motd", ada); err != nil || r.Value != "hello" {
		t.Fatalf("a built-in setting: %+v %v", r, err)
	}
}

func TestChain(t *testing.T) {
	s, pool, ctx := open(t)
	if err := s.Declare(ctx, "notes", append(declared(),
		settings.Declaration{Key: "notes.cores", Title: "Cores", Type: "integer", Scopes: []settings.Scope{"global", "host"}})); err != nil {
		t.Fatal(err)
	}
	team, project, sub := [16]byte{0xa}, [16]byte{0xb}, [16]byte{0xc}
	for _, sp := range []struct {
		id     [16]byte
		slug   string
		parent *[16]byte
	}{{team, "team", nil}, {project, "project", &team}, {sub, "sub", &project}} {
		if _, err := pool.Exec(ctx, "INSERT INTO rookery.spaces (id, slug, name, kind, owner, parent) VALUES ($1, $2, $2, 'project', 'user:root', $3)",
			sp.id, sp.slug, sp.parent); err != nil {
			t.Fatal(err)
		}
	}
	ada := settings.Target{Principal: "user:ada", Space: &sub, Host: "h1"}
	chain, err := s.Chain(ctx, ada)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range chain {
		got = append(got, string(a.Scope)+" "+a.Subject())
	}
	want := []string{"fixed ", "default ", "deployment ", "global ", "host host:h1", "space space:0a000000000000000000000000000000",
		"space space:0b000000000000000000000000000000", "space space:0c000000000000000000000000000000", "user user:ada",
		"member user:ada@space:0c000000000000000000000000000000"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("chain:\n%v\nwant\n%v", got, want)
	}
	set := func(at settings.At, v int64, locked bool) {
		t.Helper()
		if err := s.Set(ctx, "notes", "notes.fontSize", at, v, locked, "user:root"); err != nil {
			t.Fatal(err)
		}
	}
	get := func(tg settings.Target) settings.Resolved {
		t.Helper()
		r, err := s.Get(ctx, "notes", "notes.fontSize", tg)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// The space nearest wins over the team; the person over both; the
	// person in the project over the person.
	set(settings.At{Scope: settings.ScopeSpace, Space: team}, 20, false)
	if r := get(ada); r.Value != int64(20) || r.FromAt.Space != team {
		t.Fatalf("team: %+v", r)
	}
	set(settings.At{Scope: settings.ScopeSpace, Space: project}, 21, false)
	set(settings.At{Scope: settings.ScopeUser, Principal: "user:ada"}, 22, false)
	if r := get(ada); r.Value != int64(22) || r.From != settings.ScopeUser {
		t.Fatalf("user: %+v", r)
	}
	set(settings.At{Scope: settings.ScopeMember, Principal: "user:ada", Space: sub}, 23, false)
	if r := get(ada); r.Value != int64(23) || r.From != settings.ScopeMember || len(r.Layers) != 7 {
		t.Fatalf("member: %+v", r)
	}
	// Ada's value in the sub-project is not hers in the project.
	if r := get(settings.Target{Principal: "user:ada", Space: &project}); r.Value != int64(22) {
		t.Fatalf("in the project: %+v", r)
	}
	// A lock in the project holds over the people below it; the team's
	// lock holds over the project's.
	set(settings.At{Scope: settings.ScopeSpace, Space: project}, 21, true)
	if r := get(ada); r.Value != int64(21) || !r.Locked {
		t.Fatalf("project lock: %+v", r)
	}
	set(settings.At{Scope: settings.ScopeSpace, Space: team}, 20, true)
	if r := get(ada); r.Value != int64(20) || r.FromAt.Space != team {
		t.Fatalf("team lock: %+v", r)
	}
	// People's values cannot be locked; a machine's are for settings that
	// say so.
	if err := s.Set(ctx, "notes", "notes.fontSize", settings.At{Scope: settings.ScopeUser, Principal: "user:ada"}, int64(9), true, "user:ada"); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a locked person's value: %v", err)
	}
	if err := s.Set(ctx, "notes", "notes.fontSize", settings.At{Scope: settings.ScopeHost, Host: "h1"}, int64(9), false, "user:root"); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a machine's value of a setting without that scope: %v", err)
	}
	if err := s.Set(ctx, "notes", "notes.cores", settings.At{Scope: settings.ScopeHost, Host: "h1"}, int64(8), false, "user:root"); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Get(ctx, "notes", "notes.cores", ada); err != nil || r.Value != int64(8) || r.From != settings.ScopeHost {
		t.Fatalf("a machine's value: %+v %v", r, err)
	}
	if r, err := s.Get(ctx, "notes", "notes.cores", settings.Target{Host: "h2"}); err != nil || r.Value != nil {
		t.Fatalf("another machine: %+v %v", r, err)
	}
	ns, err := s.Namespaces(ctx)
	if err != nil || len(ns) != 2 || ns[0].Namespace != "rookery" || ns[1].Count != 5 {
		t.Fatalf("namespaces: %+v %v", ns, err)
	}
}

// The server config's defaults sit just above the declared ones, and its
// fixed values hold over every layer; neither is written to the table, and
// neither can be set or taken away here.
func TestServerConfigValues(t *testing.T) {
	_, pool, ctx := open(t)
	key, err := seal.ParseKey(seal.Generate())
	if err != nil {
		t.Fatal(err)
	}
	s, err := settings.New(settings.Options{Pool: pool, Key: key,
		Deployment: map[string]json.RawMessage{"notes.fontSize": json.RawMessage(`16`), "notes.wrap": json.RawMessage(`"not a boolean"`)},
		Fixed:      map[string]json.RawMessage{"notes.theme": json.RawMessage(`"dark"`), "notes.apiToken": json.RawMessage(`"from-config"`)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Declare(ctx, "notes", declared()); err != nil {
		t.Fatal(err)
	}
	space := [16]byte{2}
	ada := settings.Target{Principal: "user:ada", Space: &space}
	get := func(k string) settings.Resolved {
		t.Helper()
		r, err := s.Get(ctx, "notes", k, ada)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := get("notes.fontSize"); r.Value != int64(16) || r.From != settings.ScopeDeployment {
		t.Fatalf("the deployment's default: %+v", r)
	}
	if err := s.Set(ctx, "notes", "notes.fontSize", settings.At{Scope: settings.ScopeGlobal}, int64(18), false, "user:root"); err != nil {
		t.Fatal(err)
	}
	if r := get("notes.fontSize"); r.Value != int64(18) || r.From != settings.ScopeGlobal {
		t.Fatalf("the server's value covers the deployment's: %+v", r)
	}
	if r := get("notes.wrap"); r.Value != nil || r.From != "" || len(r.Layers) != 5 {
		t.Fatalf("a config value that does not fit is left out: %+v", r)
	}
	if err := s.Set(ctx, "notes", "notes.theme", settings.At{Scope: settings.ScopeUser, Principal: "user:ada"}, "light", false, "user:ada"); err != nil {
		t.Fatal(err)
	}
	r := get("notes.theme")
	if r.Value != "dark" || r.From != settings.ScopeFixed || !r.Locked || r.Layers[0].At.Scope != settings.ScopeFixed || !r.Layers[0].Locked {
		t.Fatalf("a fixed value holds over the person's: %+v", r)
	}
	if v, ok, err := s.SecretValue(ctx, "notes", "notes.apiToken", settings.Target{}); err != nil || !ok || v != "from-config" {
		t.Fatalf("a fixed secret: %q %v %v", v, ok, err)
	}
	if r := get("notes.apiToken"); r.Value != nil || r.Layers[0].Value != nil {
		t.Fatalf("a secret from the config never comes back: %+v", r)
	}
	for _, sc := range []settings.Scope{settings.ScopeDeployment, settings.ScopeFixed} {
		if err := s.Set(ctx, "notes", "notes.theme", settings.At{Scope: sc}, "light", false, "user:root"); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("setting at %s: %v", sc, err)
		}
		if _, err := s.Reset(ctx, "notes", "notes.theme", settings.At{Scope: sc}); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("resetting at %s: %v", sc, err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM rookery.setting_values WHERE scope IN ('deployment', 'fixed')").Scan(&n); err != nil || n != 0 {
		t.Fatalf("config values in the table: %d %v", n, err)
	}
	if _, err := settings.New(settings.Options{Pool: pool, Key: key, Fixed: map[string]json.RawMessage{"nodot": json.RawMessage(`1`)}}); err == nil {
		t.Fatal("a config key without a namespace")
	}
}

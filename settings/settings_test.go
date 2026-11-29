package settings_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/settings"
)

const manifest = `{"id": "notes", "contributes": {"settings": [
	{"key": "notes.fontSize", "title": "Font size", "type": "integer", "default": 14, "minimum": 8, "maximum": 40},
	{"key": "notes.theme", "title": "Theme", "type": "enum", "enum": ["light", "dark"], "scopes": ["user"]},
	{"key": "notes.apiToken", "title": "API token", "type": "secret", "scopes": ["global"]},
	{"key": "notes.wrap", "title": "Wrap lines", "type": "boolean"}
]}}`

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

func TestParse(t *testing.T) {
	ds, err := settings.Parse("notes", []byte(manifest))
	if err != nil || len(ds) != 4 {
		t.Fatalf("%v %v", ds, err)
	}
	if ds[0].Default != int64(14) {
		t.Fatalf("the default is %#v", ds[0].Default)
	}
	for _, bad := range []string{
		`{"contributes": {"settings": [{"key": "other.x", "title": "X", "type": "string"}]}}`,
		`{"contributes": {"settings": [{"key": "notes.x", "title": "X", "type": "colour"}]}}`,
		`{"contributes": {"settings": [{"key": "notes.x", "title": "X", "type": "enum"}]}}`,
		`{"contributes": {"settings": [{"key": "notes.x", "title": "X", "type": "integer", "default": "big"}]}}`,
		`{"contributes": {"settings": [{"key": "notes.x", "title": "X", "type": "string", "scopes": ["planet"]}]}}`,
		`{"contributes": {"settings": [{"key": "notes.x", "title": "X", "type": "string"}, {"key": "notes.x", "title": "X", "type": "string"}]}}`,
	} {
		if _, err := settings.Parse("notes", []byte(bad)); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestResolve(t *testing.T) {
	s, pool, ctx := open(t)
	if _, err := s.Get(ctx, "notes", "notes.fontSize", settings.Target{}); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("an undeclared namespace: %v", err)
	}
	if err := s.Declare(ctx, "notes", []byte(manifest)); err != nil {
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
		if err := s.Set(ctx, "notes", "notes.fontSize", st.at, st.v, "user:root"); err != nil {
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
		err := s.Set(ctx, "notes", bad.key, settings.At{Scope: bad.at, Principal: "user:ada"}, bad.v, "user:ada")
		if !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s = %v at %s: %v", bad.key, bad.v, bad.at, err)
		}
	}
	if err := s.Set(ctx, "notes", "notes.nope", settings.At{Scope: settings.ScopeGlobal}, "x", "u"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("an undeclared key: %v", err)
	}

	// A secret's value never comes back through Get or List, and is
	// sealed at rest.
	if err := s.Set(ctx, "notes", "notes.apiToken", settings.At{Scope: settings.ScopeGlobal}, "tok-123", "user:root"); err != nil {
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
	if err := s.Declare(ctx, "notes", []byte(manifest)); err != nil {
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

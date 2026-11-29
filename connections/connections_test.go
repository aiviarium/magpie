package connections_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/rookery/platform/connections"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/seal"
)

// githubApp is a plugin's type of connection, as its definition's types
// give it: owner and apiUrl are config, token and webhookSecret secrets.
func githubApp(t *testing.T, plugin string) connections.Type {
	t.Helper()
	str := schema.Named(schema.TypeString)
	secret := func(f schema.Field) schema.Field {
		f.Annotations["rookery.ui.secret"] = cbor.AppendBool(nil, true)
		return f
	}
	opt := func(f schema.Field) schema.Field { f.Flags |= schema.FieldOptional; return f }
	f := plugindef.FeatureFacet(plugin, "1.0.0",
		plugindef.ConfigField("owner", str, "Owner", nil),
		opt(plugindef.ConfigField("apiUrl", str, "API URL", nil)),
		secret(plugindef.ConfigField("token", str, "Access token", nil)),
		opt(secret(plugindef.ConfigField("webhookSecret", str, "Webhook secret", nil))))
	f.Types[0].Name = "App"
	ty, err := connections.TypeOf(plugin, f, "app", "GitHub app", "App", []string{"global", "user"}, true)
	if err != nil {
		t.Fatal(err)
	}
	return ty
}

func open(t *testing.T, o connections.Options) (*connections.Connections, *pgxpool.Pool, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	o.Pool = pool
	o.Key, _ = seal.ParseKey(seal.Generate())
	c, err := connections.Open(o)
	if err != nil {
		t.Fatal(err)
	}
	return c, pool, ctx
}

func TestTypeOf(t *testing.T) {
	ty := githubApp(t, "github")
	if len(ty.Secrets) != 2 || ty.Secrets[0].Name != "token" || !ty.Secrets[0].Required || ty.Secrets[0].Label != "Access token" ||
		ty.Secrets[1].Required || !ty.Testable || ty.Plugin != "github" || ty.ID != "github.app" {
		t.Fatalf("%+v", ty)
	}
	f, err := ty.ConfigFacet()
	if err != nil {
		t.Fatal(err)
	}
	cfg := plugindef.TypeNamed(f, "Config")
	if cfg == nil || len(cfg.Fields) != 2 {
		t.Fatalf("the secrets stayed in the config: %+v", cfg)
	}
	str := schema.Named(schema.TypeString)
	types := plugindef.FeatureFacet("github", "1.0.0", plugindef.ConfigField("x", str, "X", nil))
	for _, bad := range []struct{ name, label, config string }{{"", "X", "Config"}, {"x", "", "Config"}, {"x", "X", "Nope"}} {
		if _, err := connections.TypeOf("github", types, bad.name, bad.label, bad.config, nil, false); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	if _, err := connections.TypeOf("github", types, "x", "X", "Config", []string{"planet"}, false); !errors.Is(err, api.ErrInvalid) {
		t.Errorf("a bad scope: %v", err)
	}
}

func TestConnections(t *testing.T) {
	c, pool, ctx := open(t, connections.Options{})
	if err := c.Declare(ctx, "github", []connections.Type{githubApp(t, "github")}); err != nil {
		t.Fatal(err)
	}
	if err := c.Declare(ctx, "gitlab", []connections.Type{githubApp(t, "github")}); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("another plugin's type: %v", err)
	}
	ts, err := c.Types(ctx)
	if err != nil || len(ts) != 3 || ts[2].ID != "github.app" {
		t.Fatalf("%v %v", ts, err)
	}
	space := [16]byte{7}
	bad := []connections.New{
		{Type: "github.app", Name: "x", Scope: connections.ScopeSpace, Space: space, Config: api.Values{"owner": "a"}, Secrets: map[string][]byte{"token": []byte("t")}},
		{Type: "github.app", Name: "x", Scope: connections.ScopeGlobal, Config: api.Values{"owner": "a"}},
		{Type: "github.app", Name: "x", Scope: connections.ScopeGlobal, Config: api.Values{"owner": "a", "token": "t"}, Secrets: map[string][]byte{"token": []byte("t")}},
		{Type: "github.app", Name: "x", Scope: connections.ScopeGlobal, Config: api.Values{"owner": "a", "extra": int64(1)}, Secrets: map[string][]byte{"token": []byte("t")}},
		{Type: "github.app", Name: "x", Scope: connections.ScopeGlobal, Config: api.Values{"owner": "a", "apiUrl": int64(3)}, Secrets: map[string][]byte{"token": []byte("t")}},
		{Type: "github.app", Name: "x", Scope: connections.ScopeGlobal, Config: api.Values{}, Secrets: map[string][]byte{"token": []byte("t")}},
		{Type: "github.app", Name: "x", Scope: connections.ScopeGlobal, Config: api.Values{"owner": "a"}, Secrets: map[string][]byte{"token": []byte("t"), "other": []byte("o")}},
		{Type: "http", Name: "x", Scope: connections.ScopeGlobal, Config: api.Values{"url": "ftp://x"}},
		{Type: "http", Name: " ", Scope: connections.ScopeGlobal, Config: api.Values{"url": "https://x"}},
	}
	for i, n := range bad {
		var p *connections.Problem
		if _, err := c.Create(ctx, n); !errors.Is(err, api.ErrInvalid) || !errors.As(err, &p) {
			t.Errorf("bad %d: %v", i, err)
		}
	}
	if _, err := c.Create(ctx, connections.New{Type: "nope", Name: "x", Scope: connections.ScopeGlobal}); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("an unknown type: %v", err)
	}

	gh, err := c.Create(ctx, connections.New{Type: "github.app", Name: "Main", Scope: connections.ScopeGlobal, By: "user:root",
		Config: api.Values{"owner": "acme"}, Secrets: map[string][]byte{"token": []byte("ghp_secret")}})
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.Secrets) != 1 || gh.Secrets[0] != "token" || gh.Config["owner"] != "acme" {
		t.Fatalf("%+v", gh)
	}
	if _, err := c.Create(ctx, connections.New{Type: "github.app", Name: "main", Scope: connections.ScopeGlobal,
		Config: api.Values{"owner": "b"}, Secrets: map[string][]byte{"token": []byte("t")}}); !errors.Is(err, api.ErrExists) {
		t.Fatalf("a name taken, in any case: %v", err)
	}
	mine, err := c.Create(ctx, connections.New{Type: "github.app", Name: "Main", Scope: connections.ScopeUser, Owner: "user:ada",
		Config: api.Values{"owner": "ada"}, Secrets: map[string][]byte{"token": []byte("ada-token")}})
	if err != nil {
		t.Fatal(err)
	}
	var raw []byte
	_ = pool.QueryRow(ctx, "SELECT sealed FROM rookery.connections WHERE id = $1", gh.ID).Scan(&raw)
	if bytes.Contains(raw, []byte("ghp_secret")) {
		t.Fatal("secrets are not sealed")
	}
	// The person's own comes first, then the global one.
	if f, err := c.Find(ctx, "github.app", "main", "user:ada", nil); err != nil || f.ID != mine.ID {
		t.Fatalf("ada finds %+v %v", f, err)
	}
	if f, err := c.Find(ctx, "github.app", "Main", "user:bo", nil); err != nil || f.ID != gh.ID {
		t.Fatalf("bo finds %+v %v", f, err)
	}
	if l, err := c.List(ctx, connections.Query{Owner: "user:bo"}); err != nil || len(l) != 1 {
		t.Fatalf("bo lists %v %v", l, err)
	}
	if l, err := c.List(ctx, connections.Query{Owner: "user:ada", Types: []string{"http"}}); err != nil || len(l) != 0 {
		t.Fatalf("only some types: %v %v", l, err)
	}

	// Updates keep secrets they do not name, and never drop a required one.
	ch, err := c.Update(ctx, gh.ID, connections.Change{Set: map[string][]byte{"webhookSecret": []byte("whs")}})
	if err != nil || len(ch.Secrets) != 2 {
		t.Fatalf("%+v %v", ch, err)
	}
	if _, err := c.Update(ctx, gh.ID, connections.Change{Clear: []string{"token"}}); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("clearing a required secret: %v", err)
	}
	name := "Renamed"
	ch, err = c.Update(ctx, gh.ID, connections.Change{Name: &name, Config: api.Values{"owner": "acme2"}, Clear: []string{"webhookSecret"}})
	if err != nil || ch.Name != "Renamed" || ch.Config["owner"] != "acme2" || len(ch.Secrets) != 1 {
		t.Fatalf("%+v %v", ch, err)
	}
	sec, err := c.Secrets(ctx, gh.ID)
	if err != nil || string(sec["token"]) != "ghp_secret" || len(sec) != 1 {
		t.Fatalf("%v %v", sec, err)
	}

	// A plugin's type is tested by the plugin.
	if _, err := c.Test(ctx, gh); !errors.Is(err, connections.ErrNoTester) {
		t.Fatalf("with no tester: %v", err)
	}
	c.SetTester(func(_ context.Context, plugin string, conn connections.Connection, s map[string][]byte) (connections.Tested, error) {
		return connections.Tested{OK: plugin == "github" && string(s["token"]) == "ghp_secret", Message: "fine"}, nil
	})
	if r, err := c.Test(ctx, gh); err != nil || !r.OK {
		t.Fatalf("%+v %v", r, err)
	}

	if err := c.Forget(ctx, "github", true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, gh.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("after purging: %v", err)
	}
}

func TestBuiltinTest(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		if r.URL.Path != "/v2/" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// By default a test never reaches the server's own network.
	c, _, ctx := open(t, connections.Options{})
	reg, err := c.Create(ctx, connections.New{Type: "registry", Name: "local", Scope: connections.ScopeGlobal,
		Config: api.Values{"url": srv.URL, "username": "me"}, Secrets: map[string][]byte{"password": []byte("pw")}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.Test(ctx, reg)
	if err != nil || r.OK || !strings.Contains(r.Message, "loopback") {
		t.Fatalf("a loopback address: %+v %v", r, err)
	}

	c2, _, ctx2 := open(t, connections.Options{AllowPrivate: true})
	reg, err = c2.Create(ctx2, connections.New{Type: "registry", Name: "local", Scope: connections.ScopeGlobal,
		Config: api.Values{"url": srv.URL + "/", "username": "me"}, Secrets: map[string][]byte{"password": []byte("pw")}})
	if err != nil {
		t.Fatal(err)
	}
	r, err = c2.Test(ctx2, reg)
	if err != nil || !r.OK || r.Status != 200 || auth != "Basic bWU6cHc=" {
		t.Fatalf("%+v %v %q", r, err, auth)
	}
}

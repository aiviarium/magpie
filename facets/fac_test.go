package facets_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/apitest"
	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/rookery/platform/blobs"
	"github.com/aiviarium/rookery/platform/connections"
	"github.com/aiviarium/rookery/platform/facets"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/settings"
)

// The facilities' facets: settings, secrets, connections and
// blobs, on Postgres. A principal plugin:<id> is that plugin's host half
// serving no one, and plugin:<id>@user:<sub> serving that person.

// testCaller reads the actor from the call's principal: plugin:<id>[@<person>]
// is a plugin's host half with every permission, except the plugin bare,
// which has none.
func testCaller(_ context.Context, call *session.ServerCall) api.Actor {
	pr, _ := call.Principal()
	if rest, ok := strings.CutPrefix(pr, "plugin:"); ok {
		id, person, _ := strings.Cut(rest, "@")
		a := api.Actor{Plugin: id, Principal: person}
		if id != "bare" {
			for p := range plugindef.Permissions {
				a.Permissions = append(a.Permissions, p)
			}
		}
		return a
	}
	return api.Actor{Principal: pr}
}

// notesDeclared are the settings and the type of connection the plugin
// notes declares.
func notesDeclared(t *testing.T) ([]settings.Declaration, []connections.Type) {
	t.Helper()
	ds := []settings.Declaration{
		{Key: "notes.fontSize", Title: "Font size", Type: "integer", Default: int64(14)},
		{Key: "notes.apiToken", Title: "API token", Type: "secret", Scopes: []settings.Scope{"global"}},
	}
	str := schema.Named(schema.TypeString)
	token := plugindef.ConfigField("token", str, "Token", nil)
	token.Annotations["rookery.ui.secret"] = cbor.AppendBool(nil, true)
	f := plugindef.FeatureFacet("notes", "1.0.0", plugindef.ConfigField("host", str, "Host", nil), token)
	ty, err := connections.TypeOf("notes", f, "remote", "Remote notes", "Config", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	return ds, []connections.Type{ty}
}

const (
	notes   = "plugin:notes"
	notesMo = "plugin:notes@user:mo@login.example.test"
	other   = "plugin:other@user:mo@login.example.test"
)

type facDeps struct {
	settings    *settings.Settings
	connections *connections.Connections
	blobs       *blobs.Blobs
	dir         string
}

func newFacDeps(t *testing.T, ctx context.Context) facDeps {
	t.Helper()
	pool, err := pgxpool.New(ctx, pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	key, _ := seal.ParseKey(seal.Generate())
	st, err := settings.New(settings.Options{Pool: pool, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	co, err := connections.Open(connections.Options{Pool: pool, Key: key, AllowPrivate: true, TestTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bl, err := blobs.Open(blobs.Options{Pool: pool, Dir: dir, MaxSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return facDeps{st, co, bl, dir}
}

func newFacEnv(t *testing.T) (*env, facDeps) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	d := newFacDeps(t, ctx)
	ds, ts := notesDeclared(t)
	if err := d.settings.Declare(ctx, "notes", ds); err != nil {
		t.Fatal(err)
	}
	if err := d.connections.Declare(ctx, "notes", ts); err != nil {
		t.Fatal(err)
	}
	p := apitest.NewFake().Open()
	fs, err := facets.Build(facets.Deps{Platform: p, Settings: d.settings, Connections: d.connections, Blobs: d.blobs,
		Caller: testCaller})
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
	e := &env{t: t, ctx: ctx, p: p, client: client, types: map[string]*sval.Types{}}
	for _, f := range fs {
		e.types[f.Def.Name] = sval.New(&f.Def)
	}
	e.seen()
	return e, d
}

func TestFacilitiesImplement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	d := newFacDeps(t, ctx)
	fs, err := facets.Build(facets.Deps{Platform: apitest.NewFake().Open(), Settings: d.settings,
		Connections: d.connections, Blobs: d.blobs,
		Caller: func(context.Context, *session.ServerCall) api.Actor { return api.System }})
	if err != nil {
		t.Fatal(err)
	}
	defs := map[string]*interfaces.Def{"rookery.settings": interfaces.Settings,
		"rookery.connections": interfaces.Connections, "rookery.blobs": interfaces.Blobs}
	n := 0
	for _, f := range fs {
		def, ok := defs[f.Def.Name]
		if !ok {
			continue
		}
		n++
		conform.AssertImplements(t, f, def)
		hs := map[string]session.Handler{}
		for _, s := range f.Def.Services {
			for _, m := range s.Methods {
				hs[s.Name+"."+m.Name] = nil
			}
		}
		if miss := conform.Missing(def, hs); len(miss) > 0 {
			t.Fatalf("%s lacks %v", f.Def.Name, miss)
		}
	}
	if n != len(defs) {
		t.Fatalf("%d of the four facets", n)
	}
}

func TestSettingsFacet(t *testing.T) {
	e, _ := newFacEnv(t)
	st := e.ty("rookery.settings")
	const fs = "rookery.settings"
	get := func(as string, space any) map[string]any {
		t.Helper()
		in := map[string]any{"namespace": "notes", "key": "notes.fontSize"}
		if space != nil {
			in["space"] = space
		}
		return e.fields(fs, "Setting", e.must(as, fs, "Settings.get", st.MustStruct("SettingKey", in)))
	}
	set := func(as, scope string, space any, v int64) error {
		in := map[string]any{"namespace": "notes", "key": "notes.fontSize", "scope": st.Enum("Scope." + scope),
			"value": st.MustUnion("Value", "int", v)}
		if space != nil {
			in["space"] = space
		}
		_, err := e.call(as, fs, "Settings.set", st.MustStruct("SetSetting", in))
		return err
	}
	intOf := func(s map[string]any) any {
		u := s["value"].(value.Union)
		return u.Value
	}
	if s := get(mo, nil); intOf(s) != int64(14) || st.EnumName(s["from"]) != "default" {
		t.Fatalf("%v", s)
	}
	// The default belongs to the namespace's owner; global to admins.
	wantCode(t, "mo changing the default", set(mo, "default", nil, 15), status.PermissionDenied)
	wantCode(t, "another plugin changing it", set(other, "default", nil, 15), status.PermissionDenied)
	if err := set(notes, "default", nil, 15); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "a plugin setting the global value", set(notes, "global", nil, 16), status.PermissionDenied)
	if err := set(ada, "global", nil, 16); err != nil {
		t.Fatal(err)
	}
	space := [16]byte{9}
	sp := value.UUID(space)
	wantCode(t, "mo setting a space it does not manage", set(mo, "space", sp, 17), status.PermissionDenied)
	if _, err := e.p.Access().Grant(e.ctx, api.ResourceGrant{Resource: facets.SpaceURI(space), Principal: mo, Level: api.LevelManage, CreatedBy: ada}); err != nil {
		t.Fatal(err)
	}
	if err := set(mo, "space", sp, 17); err != nil {
		t.Fatal(err)
	}
	changes := e.p.Events().Subscribe(e.ctx, api.Actor{Principal: mo}, []string{facets.ChangedEvent})
	if err := set(mo, "user", nil, 18); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-changes:
		pl, _ := ev.Payload.(map[string]any)
		if pl["key"] != "notes.fontSize" || pl["scope"] != "user" || len(ev.Audience.Principals) != 1 || ev.Audience.Principals[0] != mo {
			t.Fatalf("changed event: %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no settings.changed event")
	}
	if s := get(mo, sp); intOf(s) != int64(18) || st.EnumName(s["from"]) != "user" {
		t.Fatalf("mo in the space: %v", s)
	}
	if s := get(ada, sp); intOf(s) != int64(17) {
		t.Fatalf("ada in the space: %v", s)
	}
	if s := get(ada, nil); intOf(s) != int64(16) {
		t.Fatalf("ada: %v", s)
	}
	// A plugin serving mo reads as mo, and only in its own namespace.
	if s := get(notesMo, nil); intOf(s) != int64(18) {
		t.Fatalf("notes for mo: %v", s)
	}
	_, err := e.call(other, fs, "Settings.get", st.MustStruct("SettingKey", map[string]any{"namespace": "notes", "key": "notes.fontSize"}))
	wantCode(t, "another plugin's namespace", err, status.PermissionDenied)

	// A secret setting never comes back.
	if _, err := e.call(ada, fs, "Settings.set", st.MustStruct("SetSetting", map[string]any{"namespace": "notes", "key": "notes.apiToken",
		"scope": st.Enum("Scope.global"), "value": text(st, "tok")})); err != nil {
		t.Fatal(err)
	}
	l, _ := e.must(mo, fs, "Settings.list", st.MustStruct("SettingsQuery", map[string]any{"namespace": "notes"})).([]any)
	if len(l) != 2 {
		t.Fatalf("%v", l)
	}
	for _, x := range l {
		s := e.fields(fs, "Setting", x)
		if s["key"] == "notes.apiToken" && s["value"] != nil {
			t.Fatal("a secret setting's value came back")
		}
	}
	_, err = e.call(mo, fs, "Settings.reset", st.MustStruct("ResetSetting", map[string]any{"namespace": "notes", "key": "notes.fontSize", "scope": st.Enum("Scope.global")}))
	wantCode(t, "mo resetting the global value", err, status.PermissionDenied)
}

// A client keeps its own values under client., as a person's prefs on the
// hub: the person's own (user), theirs in a space (member) and the space's
// shared one (space), read with the layers and taken away with reset.
func TestClientValuesFacet(t *testing.T) {
	e, _ := newFacEnv(t)
	st := e.ty("rookery.settings")
	const fs, key = "rookery.settings", "client.atlas.home"
	space := [16]byte{7}
	sp := value.UUID(space)
	where := func(in map[string]any, scope string, space any) map[string]any {
		in["namespace"], in["key"] = "rookery", key
		if scope != "" {
			in["scope"] = st.Enum("Scope." + scope)
		}
		if space != nil {
			in["space"] = space
		}
		return in
	}
	get := func(as string, space any) map[string]any {
		t.Helper()
		return e.fields(fs, "Setting", e.must(as, fs, "Settings.get", st.MustStruct("SettingKey", where(map[string]any{}, "", space))))
	}
	set := func(as, scope string, space any, v string) error {
		_, err := e.call(as, fs, "Settings.set", st.MustStruct("SetSetting", where(map[string]any{"value": text(st, v)}, scope, space)))
		return err
	}
	reset := func(as, scope string, space any) error {
		_, err := e.call(as, fs, "Settings.reset", st.MustStruct("ResetSetting", where(map[string]any{}, scope, space)))
		return err
	}
	valueOf := func(s map[string]any) any {
		if u, ok := s["value"].(value.Union); ok {
			return u.Value
		}
		return nil
	}
	shared := func(s map[string]any) any {
		for _, l := range s["layers"].([]any) {
			l := e.fields(fs, "SettingLayer", l)
			if st.EnumName(l["scope"]) == "space" && l["space"] == sp && l["set"] == true {
				return valueOf(l)
			}
		}
		return nil
	}
	if s := get(mo, nil); valueOf(s) != nil {
		t.Fatalf("nothing set: %v", s)
	}
	if err := set(mo, "user", nil, "mine"); err != nil {
		t.Fatal(err)
	}
	if s := get(mo, nil); valueOf(s) != "mine" || st.EnumName(s["from"]) != "user" {
		t.Fatalf("mo: %v", s)
	}
	if s := get(ada, nil); valueOf(s) != nil {
		t.Fatalf("ada reads mo's value: %v", s)
	}
	// In a space: mo's own there needs view, the shared one manage.
	wantCode(t, "mo in a space it can't see", set(mo, "member", sp, "mine there"), status.PermissionDenied)
	if _, err := e.p.Access().Grant(e.ctx, api.ResourceGrant{Resource: facets.SpaceURI(space), Principal: mo, Level: api.LevelView, CreatedBy: ada}); err != nil {
		t.Fatal(err)
	}
	if err := set(mo, "member", sp, "mine there"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "mo sharing in a space it views", set(mo, "space", sp, "ours"), status.PermissionDenied)
	if err := set(ada, "space", sp, "ours"); err != nil {
		t.Fatal(err)
	}
	if s := get(mo, sp); valueOf(s) != "mine there" || shared(s) != "ours" {
		t.Fatalf("mo in the space: %v", s)
	}
	if err := reset(mo, "member", sp); err != nil {
		t.Fatal(err)
	}
	if s := get(mo, sp); valueOf(s) != "mine" {
		t.Fatalf("mo's own covers the space's: %v", s)
	}
	if err := reset(mo, "user", nil); err != nil {
		t.Fatal(err)
	}
	if s := get(mo, sp); valueOf(s) != "ours" || st.EnumName(s["from"]) != "space" {
		t.Fatalf("the space's shows through: %v", s)
	}
	wantCode(t, "mo resetting the shared one", reset(mo, "space", sp), status.PermissionDenied)
	wantCode(t, "a global value", set(ada, "global", nil, "all"), status.InvalidArgument)
	wantCode(t, "a plugin's host half", set("plugin:notes@user:mo@login.example.test", "user", nil, "x"), status.PermissionDenied)
}

// A plugin calls only the facets its manifest's permissions grant.
func TestPluginPermissions(t *testing.T) {
	e, _ := newFacEnv(t)
	st := e.ty("rookery.secrets")
	in := st.MustStruct("SetSecret", map[string]any{"key": st.MustStruct("SecretKey", map[string]any{"namespace": "bare", "name": "api",
		"scope": st.Enum("SecretScope.global")}), "value": []byte("x")})
	_, err := e.call("plugin:bare", "rookery.secrets", "Secrets.set", in)
	wantCode(t, "a plugin without secrets:read", err, status.PermissionDenied)
	if err == nil || !strings.Contains(err.Error(), "secrets:read") {
		t.Fatalf("the refusal names the permission: %v", err)
	}
	if _, err := e.call("plugin:with", "rookery.secrets", "Secrets.set", in); code(err) == status.PermissionDenied && strings.Contains(err.Error(), "plugin.json") {
		t.Fatalf("a plugin with the permission: %v", err)
	}
	// Its types of connection need none.
	if _, err := e.call("plugin:bare@user:mo@login.example.test", "rookery.connections", "Connections.types", nil); err != nil {
		t.Fatalf("connections: %v", err)
	}
	// The people of the installation need people:view; the caller does not.
	_, err = e.call("plugin:bare@user:mo@login.example.test", "rookery.users", "Users.list", e.ty("rookery.users").MustStruct("UserQuery", map[string]any{"includeDisabled": false}))
	wantCode(t, "a plugin without people:view", err, status.PermissionDenied)
	if _, err := e.call("plugin:bare@user:mo@login.example.test", "rookery.users", "Users.me", nil); code(err) == status.PermissionDenied {
		t.Fatalf("Users.me: %v", err)
	}
}

func TestSecretsFacet(t *testing.T) {
	e, _ := newFacEnv(t)
	st := e.ty("rookery.secrets")
	const fs = "rookery.secrets"
	key := func(ns, name, scope string) value.Struct {
		return st.MustStruct("SecretKey", map[string]any{"namespace": ns, "name": name, "scope": st.Enum("SecretScope." + scope)})
	}
	set := func(as string, k value.Struct, v string) error {
		_, err := e.call(as, fs, "Secrets.set", st.MustStruct("SetSecret", map[string]any{"key": k, "value": []byte(v)}))
		return err
	}
	if err := set(notes, key("notes", "api", "global"), "g"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "a person setting a namespace's secret", set(mo, key("notes", "api", "global"), "x"), status.PermissionDenied)
	wantCode(t, "another plugin's namespace", set(other, key("notes", "api", "user"), "x"), status.PermissionDenied)
	if err := set(mo, key("notes", "api", "user"), "mine"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		as   string
		k    value.Struct
		want string
	}{{notes, key("notes", "api", "global"), "g"}, {ada, key("notes", "api", "global"), "g"},
		{mo, key("notes", "api", "user"), "mine"}, {notesMo, key("notes", "api", "user"), "mine"}} {
		if v := e.must(c.as, fs, "Secrets.get", c.k); !bytes.Equal(v.([]byte), []byte(c.want)) {
			t.Fatalf("%s: %q", c.as, v)
		}
	}
	_, err := e.call(mo, fs, "Secrets.get", key("notes", "api", "global"))
	wantCode(t, "mo reading a namespace's secret", err, status.PermissionDenied)
	if _, err := e.call(ada, fs, "Secrets.get", key("notes", "api", "user")); code(err) != status.NotFound {
		t.Fatalf("ada has no secret of her own: %v", err)
	}
	l, _ := e.must(mo, fs, "Secrets.list", st.MustStruct("SecretQuery", map[string]any{})).([]any)
	if len(l) != 1 {
		t.Fatalf("mo lists %v", l)
	}
	l, _ = e.must(ada, fs, "Secrets.list", st.MustStruct("SecretQuery", map[string]any{"namespace": "notes"})).([]any)
	if len(l) != 1 {
		t.Fatalf("ada lists %v", l)
	}
	if _, err := e.call(mo, fs, "Secrets.rename", st.MustStruct("RenameSecret", map[string]any{"key": key("notes", "api", "user"), "name": "api2"})); err != nil {
		t.Fatal(err)
	}
	e.must(mo, fs, "Secrets.delete", key("notes", "api2", "user"))
	_, err = e.call(mo, fs, "Secrets.delete", key("notes", "api", "global"))
	wantCode(t, "mo deleting a namespace's secret", err, status.PermissionDenied)

	// Rookery's own secrets are not served, to an administrator or anyone.
	own := api.SecretKey{Namespace: api.RookeryNamespace, Name: "mesh.online-ca-key"}
	if err := e.p.Secrets().Set(e.ctx, own, []byte("key"), "node:rookery"); err != nil {
		t.Fatal(err)
	}
	for _, as := range []string{ada, "node:rookery"} {
		for _, scope := range []string{"global", "user"} {
			k := key(api.RookeryNamespace, own.Name, scope)
			wantCode(t, as+" setting a rookery secret", set(as, k, "x"), status.PermissionDenied)
			_, err = e.call(as, fs, "Secrets.get", k)
			wantCode(t, as+" reading a rookery secret", err, status.PermissionDenied)
			_, err = e.call(as, fs, "Secrets.delete", k)
			wantCode(t, as+" deleting a rookery secret", err, status.PermissionDenied)
			_, err = e.call(as, fs, "Secrets.rename", st.MustStruct("RenameSecret", map[string]any{"key": k, "name": "x"}))
			wantCode(t, as+" renaming a rookery secret", err, status.PermissionDenied)
		}
		_, err = e.call(as, fs, "Secrets.list", st.MustStruct("SecretQuery", map[string]any{"namespace": api.RookeryNamespace}))
		wantCode(t, as+" listing rookery secrets", err, status.PermissionDenied)
		all, _ := e.must(as, fs, "Secrets.list", st.MustStruct("SecretQuery", map[string]any{})).([]any)
		for _, i := range all {
			if ns := sval.String(e.fields(fs, "SecretKey", e.fields(fs, "SecretInfo", i)["key"]), "namespace"); ns == api.RookeryNamespace {
				t.Fatalf("%s lists a rookery secret", as)
			}
		}
	}
	if v, err := e.p.Secrets().Get(e.ctx, own); err != nil || string(v) != "key" {
		t.Fatalf("the secret itself: %q %v", v, err)
	}
}

func TestConnectionsFacet(t *testing.T) {
	e, d := newFacEnv(t)
	ct := e.ty("rookery.connections")
	const fs = "rookery.connections"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	types, _ := e.must(mo, fs, "Connections.types", nil).([]any)
	if len(types) != 3 {
		t.Fatalf("%d types", len(types))
	}
	if ts, _ := e.must(notes, fs, "Connections.types", nil).([]any); len(ts) != 3 {
		t.Fatalf("a plugin sees %d types", len(ts))
	}
	create := func(as, typ, name, scope string, cfg map[string]any, sec map[string]any) (map[string]any, error) {
		out, err := e.call(as, fs, "Connections.create", ct.MustStruct("CreateConnection", map[string]any{"type": typ, "name": name,
			"scope": ct.Enum("ConnectionScope." + scope), "config": cfg, "secrets": sec}))
		if err != nil {
			return nil, err
		}
		return e.fields(fs, "Connection", out), nil
	}
	cfg := map[string]any{"url": text(ct, srv.URL)}
	_, err := create(mo, "http", "api", "global", cfg, map[string]any{"token": []byte("good")})
	wantCode(t, "mo making a global connection", err, status.PermissionDenied)
	_, err = create(mo, "notes.remote", "n", "user", map[string]any{}, map[string]any{"token": []byte("t")})
	wantCode(t, "a config the schema refuses", err, status.InvalidArgument)
	g, err := create(ada, "http", "api", "global", cfg, map[string]any{"token": []byte("good")})
	if err != nil {
		t.Fatal(err)
	}
	mine, err := create(mo, "notes.remote", "work", "user", map[string]any{"host": text(ct, "n.example")}, map[string]any{"token": []byte("mo-token")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = create(other, "notes.remote", "x", "user", map[string]any{"host": text(ct, "n.example")}, map[string]any{"token": []byte("t")})
	wantCode(t, "a plugin making another's type", err, status.PermissionDenied)

	// mo sees the global connection and its own; bo would not see mo's.
	if l, _ := e.must(mo, fs, "Connections.list", ct.MustStruct("ConnectionQuery", map[string]any{})).([]any); len(l) != 2 {
		t.Fatalf("mo lists %d", len(l))
	}
	if l, _ := e.must("user:bo", fs, "Connections.list", ct.MustStruct("ConnectionQuery", map[string]any{})).([]any); len(l) != 1 {
		t.Fatalf("bo lists %d", len(l))
	}
	_, err = e.call("user:bo", fs, "Connections.get", mine["id"])
	wantCode(t, "bo reading mo's", err, status.NotFound)

	// Tests: http through the guarded client, a plugin type through its tester.
	tested := e.fields(fs, "ConnectionTested", e.must(ada, fs, "Connections.test", g["id"]))
	if tested["ok"] != true {
		t.Fatalf("%v", tested)
	}
	_, err = e.call(mo, fs, "Connections.test", mine["id"])
	wantCode(t, "no tester wired", err, status.Unavailable)
	d.connections.SetTester(func(_ context.Context, plugin string, _ connections.Connection, s map[string][]byte) (connections.Tested, error) {
		return connections.Tested{OK: plugin == "notes" && string(s["token"]) == "mo-token"}, nil
	})
	if tested := e.fields(fs, "ConnectionTested", e.must(mo, fs, "Connections.test", mine["id"])); tested["ok"] != true {
		t.Fatalf("%v", tested)
	}

	// Credentials go only to the declaring plugin, as the person served.
	named := ct.MustUnion("ConnectionRef", "named", ct.MustStruct("NamedConnection", map[string]any{"type": "notes.remote", "name": "work"}))
	cred := e.fields(fs, "Credential", e.must(notesMo, fs, "Credentials.resolve", named))
	if tok := secretOf(cred["secrets"], "token"); string(tok) != "mo-token" {
		t.Fatalf("resolved %#v", cred["secrets"])
	}
	_, err = e.call(mo, fs, "Credentials.resolve", named)
	wantCode(t, "a person resolving", err, status.PermissionDenied)
	_, err = e.call(other, fs, "Credentials.resolve", named)
	if c := code(err); c != status.PermissionDenied && c != status.NotFound {
		t.Fatalf("another plugin resolving: %v", err)
	}
	_, err = e.call("plugin:notes@user:bo", fs, "Credentials.resolve", named)
	wantCode(t, "resolving as bo", err, status.NotFound)

	// Updates and removal need manage.
	_, err = e.call(mo, fs, "Connections.update", ct.MustStruct("UpdateConnection", map[string]any{"id": g["id"],
		"setSecrets": map[string]any{"token": []byte("x")}, "clearSecrets": []any{}}))
	wantCode(t, "mo changing the global one", err, status.PermissionDenied)
	u := e.fields(fs, "Connection", e.must(mo, fs, "Connections.update", ct.MustStruct("UpdateConnection", map[string]any{"id": mine["id"],
		"name": "home", "setSecrets": map[string]any{}, "clearSecrets": []any{}})))
	if u["name"] != "home" {
		t.Fatalf("%v", u)
	}
	_, err = e.call(mo, fs, "Connections.remove", g["id"])
	wantCode(t, "mo removing the global one", err, status.PermissionDenied)
	e.must(mo, fs, "Connections.remove", mine["id"])
	e.must(mo, fs, "Connections.remove", mine["id"])
}

// secretOf is one secret of a decoded Map(String, Bytes).
func secretOf(v any, name string) []byte {
	switch m := v.(type) {
	case map[string]any:
		b, _ := m[name].([]byte)
		return b
	case cbor.Map:
		for _, p := range m {
			if p.Key == name {
				b, _ := p.Value.([]byte)
				return b
			}
		}
	}
	return nil
}

func TestBlobsFacet(t *testing.T) {
	e, _ := newFacEnv(t)
	bt := e.ty("rookery.blobs")
	const fs = "rookery.blobs"
	data := bytes.Repeat([]byte("sparrow "), 20000) // 160 KB, several frames
	sum := sha256.Sum256(data)
	put := func(as string, b []byte, h []byte) (any, error) {
		in := map[string]any{"name": "a.bin", "contentType": "application/x-test", "data": value.Token(1), "size": uint64(len(b))}
		if h != nil {
			in["sha256"] = h
		}
		cc := e.open(as, fs, "Blobs.put", bt.MustStruct("BlobPut", in))
		w := cc.Writer(e.ctx, 1)
		go func() {
			_, _ = w.Write(b)
			_ = w.Close()
		}()
		return cc.Response(e.ctx)
	}
	out, err := put(mo, data, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	info := e.fields(fs, "BlobInfo", out)
	if info["size"] != uint64(len(data)) || !bytes.Equal(info["sha256"].([]byte), sum[:]) {
		t.Fatalf("%v", info)
	}
	_, err = put(mo, data, make([]byte, 32))
	wantCode(t, "a wrong hash", err, status.DataLoss)
	_, err = put(mo, make([]byte, 2<<20), nil)
	wantCode(t, "too large", err, status.ResourceExhausted)

	read := func(as string, off, n uint64) ([]byte, error) {
		in := map[string]any{"id": info["id"]}
		if off > 0 {
			in["offset"] = off
		}
		if n > 0 {
			in["length"] = n
		}
		cc := e.open(as, fs, "Blobs.read", bt.MustStruct("BlobRead", in))
		out, err := cc.Response(e.ctx)
		if err != nil {
			return nil, err
		}
		bd := e.fields(fs, "BlobData", out)
		r := cc.Reader(uint64(bd["data"].(value.Token)))
		return io.ReadAll(readCtx{e.ctx, r})
	}
	got, err := read(mo, 0, 0)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read %d bytes, %v", len(got), err)
	}
	got, err = read(mo, 8, 7)
	if err != nil || string(got) != "sparrow" {
		t.Fatalf("a range: %q %v", got, err)
	}
	if got, err := read(ada, 0, 0); err != nil || len(got) != len(data) {
		t.Fatalf("an admin reads: %d %v", len(got), err)
	}
	_, err = read("user:bo", 0, 0)
	wantCode(t, "bo reading mo's blob", err, status.NotFound)
	_, err = read(mo, uint64(len(data))+1, 0)
	wantCode(t, "past the end", err, status.OutOfRange)

	_, err = e.call("user:bo", fs, "Blobs.delete", info["id"])
	wantCode(t, "bo deleting mo's blob", err, status.PermissionDenied)
	e.must(mo, fs, "Blobs.delete", info["id"])
	e.must(mo, fs, "Blobs.delete", info["id"])
	_, err = e.call(mo, fs, "Blobs.get", info["id"])
	wantCode(t, "after delete", err, status.NotFound)
}

type readCtx struct {
	ctx context.Context
	r   *session.ByteReader
}

func (r readCtx) Read(p []byte) (int, error) { return r.r.ReadContext(r.ctx, p) }

func TestPluginNotify(t *testing.T) {
	e, _ := newFacEnv(t)
	if _, err := e.p.Users().Seen(e.ctx, ada); err != nil {
		t.Fatal(err)
	}
	nt := e.ty("rookery.notify")
	plug := func(kind string) error {
		_, err := e.call(notes, "rookery.notify", "Notify.send", nt.MustStruct("Send", map[string]any{"to": ada, "kind": kind, "title": "Hi",
			"data": map[string]any{}, "actions": []any{}}))
		return err
	}
	wantCode(t, "a plugin sending another's kind", plug("host.0a.x"), status.PermissionDenied)
	if err := plug("notes.reminder"); err != nil {
		t.Fatalf("a plugin sending its own kind: %v", err)
	}
	pg, err := e.p.Notify().List(e.ctx, ada, api.NotifyQuery{})
	if err != nil || len(pg.Notifications) != 1 || pg.Notifications[0].From != notes {
		t.Fatalf("%+v %v", pg, err)
	}
}

// A picture is a small image the person put; once it is theirs, everyone
// on the server reads it, and taking it away makes it private again.
func TestAvatar(t *testing.T) {
	e, _ := newFacEnv(t)
	bt, ut := e.ty("rookery.blobs"), e.ty("rookery.users")
	put := func(as, contentType string, b []byte) any {
		t.Helper()
		in := map[string]any{"name": "me.png", "contentType": contentType, "data": value.Token(1), "size": uint64(len(b))}
		cc := e.open(as, "rookery.blobs", "Blobs.put", bt.MustStruct("BlobPut", in))
		w := cc.Writer(e.ctx, 1)
		go func() {
			_, _ = w.Write(b)
			_ = w.Close()
		}()
		out, err := cc.Response(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return e.fields("rookery.blobs", "BlobInfo", out)["id"]
	}
	png := put(mo, "image/png", []byte("\x89PNG not really"))
	update := func(as string, in map[string]any) (any, error) {
		return e.call(as, "rookery.users", "Users.updateMe", ut.MustStruct("ProfileUpdate", in))
	}
	_, err := update(ada, map[string]any{"avatar": png})
	wantCode(t, "ada takes mo's blob as a picture", err, status.InvalidArgument)
	_, err = update(mo, map[string]any{"avatar": put(mo, "image/svg+xml", []byte("<svg/>"))})
	wantCode(t, "an SVG picture", err, status.InvalidArgument)
	u := e.fields("rookery.users", "User", e.must(mo, "rookery.users", "Users.updateMe", ut.MustStruct("ProfileUpdate", map[string]any{"avatar": png})))
	if u["avatar"] != png {
		t.Fatalf("mo's picture: %v", u["avatar"])
	}
	if _, err := e.call("user:bo", "rookery.blobs", "Blobs.get", png); err != nil {
		t.Fatalf("bo reads mo's picture: %v", err)
	}
	u = e.fields("rookery.users", "User", e.must(mo, "rookery.users", "Users.updateMe", ut.MustStruct("ProfileUpdate", map[string]any{"removeAvatar": true})))
	if u["avatar"] != nil {
		t.Fatalf("the picture taken away: %v", u["avatar"])
	}
	_, err = e.call("user:bo", "rookery.blobs", "Blobs.get", png)
	wantCode(t, "bo reads mo's blob that is no picture now", err, status.NotFound)
}

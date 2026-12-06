package facets_test

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	pgapps "github.com/aiviarium/magpie/pg/apps"
	pgsettings "github.com/aiviarium/magpie/pg/settings"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/apps"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/facets"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	pgdata "github.com/aiviarium/magpie/pg/data"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/settings"
)

// magpie.apps: node:shop declares app shop. ada is the administrator,
// mo a person.

const shop = "node:shop"

const (
	shopOrders = `[{"name": "orders", "fields": [{"name": "item", "type": "text", "required": true}]}]`
	shopBoth   = `[{"name": "orders", "fields": [{"name": "item", "type": "text", "required": true}]},
		{"name": "carts", "scope": "global", "fields": [{"name": "note", "type": "text"}]}]`
	shopRenamed  = `[{"name": "orders", "fields": [{"name": "product", "type": "text", "required": true}]}]`
	shopSettings = `[{"key": "shop.currency", "title": "Currency", "type": "enum", "enum": ["EUR", "USD"], "default": "EUR"}]`
	shopTax      = `[{"key": "shop.tax", "title": "Tax", "type": "number", "default": 19}]`
)

type appsEnv struct {
	*env
	data     data.Storage
	settings *settings.Settings
}

func newAppsEnv(t *testing.T) appsEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	kb := make([]byte, 32)
	_, _ = rand.Read(kb)
	key, _ := seal.NewKey(kb)
	st, err := store.Open(ctx, store.Options{URL: pgtest.URL(t), Key: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	d, err := pgdata.New(pgdata.Options{Pool: st.Pool(), Platform: st})
	if err != nil {
		t.Fatal(err)
	}
	se, err := settings.New(settings.Options{Storage: pgsettings.Storage{Pool: st.Pool()}, Key: key, Builtin: settings.Magpie})
	if err != nil {
		t.Fatal(err)
	}
	a, err := apps.New(apps.Options{Storage: pgapps.Storage{Pool: st.Pool()}, Data: d, Settings: se})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: st, Data: d, Settings: se, Apps: a, Caller: testCaller})
	if err != nil {
		t.Fatal(err)
	}
	srv := node.New(node.Options{ID: "magpie"})
	for _, f := range fs {
		if f.Def.Name == "magpie.apps" {
			conform.AssertImplements(t, f, interfaces.Apps)
		}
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
	}
	e.seen()
	return appsEnv{e, d, se}
}

func (e appsEnv) declare(as string, in map[string]any) (map[string]any, error) {
	e.t.Helper()
	out, err := e.call(as, "magpie.apps", "Apps.declare", e.ty("magpie.apps").MustStruct("AppDeclaration", in))
	if err != nil {
		return nil, err
	}
	return e.fields("magpie.apps", "App", out), nil
}

func strs(v any) []string {
	l, _ := v.([]any)
	out := make([]string, len(l))
	for i, x := range l {
		out[i], _ = x.(string)
	}
	return out
}

func sameStrs(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestAppsDeclare(t *testing.T) {
	e := newAppsEnv(t)
	at := e.ty("magpie.apps")

	// Its own namespace, by default; not another's, not magpie's.
	app, err := e.declare(shop, map[string]any{"version": "1.0.0", "collections": []byte(shopOrders), "settings": []byte(shopSettings),
		"spaceKinds": []any{at.MustStruct("AppSpaceKind", map[string]any{"id": "store", "title": "Store"})}})
	if err != nil {
		t.Fatal(err)
	}
	if app["namespace"] != "shop" || app["version"] != "1.0.0" || app["declaredBy"] != shop ||
		!sameStrs(strs(app["collections"]), "orders") || !sameStrs(strs(app["settings"]), "shop.currency") || !sameStrs(strs(app["spaceKinds"]), "store") {
		t.Fatalf("declared: %v", app)
	}
	_, err = e.declare(shop, map[string]any{"namespace": "board", "version": "1"})
	wantCode(t, "shop declares board", err, status.PermissionDenied)
	_, err = e.declare(mo, map[string]any{"version": "1"})
	wantCode(t, "a person declares no namespace", err, status.InvalidArgument)
	_, err = e.declare(mo, map[string]any{"namespace": "shop", "version": "1"})
	wantCode(t, "a person declares shop", err, status.PermissionDenied)
	_, err = e.declare(ada, map[string]any{"namespace": "magpie", "version": "1"})
	wantCode(t, "magpie's own namespace", err, status.InvalidArgument)
	_, err = e.declare(shop, map[string]any{"version": ""})
	wantCode(t, "no version", err, status.InvalidArgument)
	_, err = e.declare(shop, map[string]any{"version": "1", "settings": []byte(`[{"key": "other.x", "title": "X", "type": "string"}]`)})
	wantCode(t, "a setting outside the namespace", err, status.InvalidArgument)

	// The same again changes nothing; an administrator may declare it.
	if app, err = e.declare(ada, map[string]any{"namespace": "shop", "version": "1.0.0", "collections": []byte(shopOrders), "settings": []byte(shopSettings)}); err != nil {
		t.Fatal(err)
	}
	if app["declaredBy"] != ada || !sameStrs(strs(app["collections"]), "orders") {
		t.Fatalf("again: %v", app)
	}

	// Without prune, what it leaves out stays.
	if app, err = e.declare(shop, map[string]any{"version": "1.1.0", "collections": []byte(shopBoth), "settings": []byte(shopTax)}); err != nil {
		t.Fatal(err)
	}
	if !sameStrs(strs(app["collections"]), "carts", "orders") || !sameStrs(strs(app["settings"]), "shop.currency", "shop.tax") {
		t.Fatalf("grown: %v", app)
	}
	if r, err := e.settings.Get(e.ctx, "shop", "shop.tax", settings.Target{}); err != nil || r.Value != int64(19) {
		t.Fatalf("the declared default: %+v %v", r, err)
	}

	// A change that would lose data fails, naming the field, and changes
	// nothing.
	_, err = e.declare(shop, map[string]any{"version": "2", "collections": []byte(shopRenamed)})
	wantCode(t, "a field dropped", err, status.FailedPrecondition)
	if got := e.must(shop, "magpie.apps", "Apps.get", "shop"); e.fields("magpie.apps", "App", got)["version"] != "1.1.0" {
		t.Fatalf("after the refused change: %v", got)
	}

	// Prune drops an empty collection and the settings left out; one that
	// holds rows stops the declaration.
	if _, err := e.data.Insert(e.ctx, api.Actor{Principal: shop}, data.Insert{Collection: data.Ref{Namespace: "shop", Name: "carts"},
		Values: api.Values{"note": "a test cart"}}, ""); err != nil {
		t.Fatal(err)
	}
	_, err = e.declare(shop, map[string]any{"version": "3", "collections": []byte(shopOrders), "settings": []byte(shopTax), "prune": true})
	wantCode(t, "pruning a collection with rows", err, status.FailedPrecondition)
	if app, err = e.declare(shop, map[string]any{"version": "3", "collections": []byte(shopBoth), "settings": []byte(shopTax), "prune": true}); err != nil {
		t.Fatal(err)
	}
	if !sameStrs(strs(app["collections"]), "carts", "orders") || !sameStrs(strs(app["settings"]), "shop.tax") {
		t.Fatalf("settings pruned: %v", app)
	}

	// Everyone lists them; remove is the app's or an administrator's, and
	// keeps the rows unless purged.
	if l, _ := e.must(mo, "magpie.apps", "Apps.list", nil).([]any); len(l) != 1 {
		t.Fatalf("list: %v", l)
	}
	_, err = e.call(mo, "magpie.apps", "Apps.remove", at.MustStruct("RemoveApp", map[string]any{"namespace": "shop"}))
	wantCode(t, "mo removes shop", err, status.PermissionDenied)
	e.must(shop, "magpie.apps", "Apps.remove", at.MustStruct("RemoveApp", map[string]any{"namespace": "shop"}))
	_, err = e.call(mo, "magpie.apps", "Apps.get", "shop")
	wantCode(t, "a removed app", err, status.NotFound)
	if app, err = e.declare(shop, map[string]any{"version": "4", "collections": []byte(shopOrders)}); err != nil {
		t.Fatal(err)
	}
	if !sameStrs(strs(app["collections"]), "carts", "orders") {
		t.Fatalf("declared again after removal: %v", app)
	}
	if full, err := e.data.Holds(e.ctx, "shop", "carts"); err != nil || !full {
		t.Fatalf("the cart kept: %v %v", full, err)
	}
	e.must(ada, "magpie.apps", "Apps.remove", at.MustStruct("RemoveApp", map[string]any{"namespace": "shop", "purge": true}))
	if cols, err := e.data.Declared(e.ctx, "shop"); err != nil || cols != nil {
		t.Fatalf("purged: %v %v", cols, err)
	}
}

func TestNodeNamespaceWithDots(t *testing.T) {
	e := newAppsEnv(t)
	const host = "node:host.0a1b"
	app, err := e.declare(host, map[string]any{"version": "1.0.0"})
	if err != nil {
		t.Fatalf("a host node declares its namespace: %v", err)
	}
	if app["namespace"] != "host-0a1b" || app["declaredBy"] != host {
		t.Fatalf("the host's namespace: %+v", app)
	}
	_, err = e.declare(host, map[string]any{"namespace": "docs", "version": "1"})
	wantCode(t, "a host declares another app", err, status.PermissionDenied)
}

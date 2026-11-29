package exthost_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"
	"github.com/aiviarium/sparrow/go/wire"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/exthost"
)

func repo(t *testing.T) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

func bun(t *testing.T) string {
	b, err := exthost.FindBun()
	if err != nil {
		t.Skip(err)
	}
	if err := exthost.CheckCheckout(repo(t)); err != nil {
		t.Skip(err)
	}
	return b
}

// storage is a stand-in rookery.storage: get and set, recording the actor
// of each call as Go resolved it from the token.
type storage struct {
	mu     sync.Mutex
	actors []api.Actor
	vals   map[string]any
	kinds  []string // the job kinds handled, as plugin/kind
}

func (st *storage) facet(caller func(context.Context, *session.ServerCall) api.Actor) *node.Facet {
	t := sval.New(conform.Facet(interfaces.Storage, "rookery.storage"))
	record := func(ctx context.Context, call *session.ServerCall) {
		st.mu.Lock()
		st.actors = append(st.actors, caller(ctx, call))
		st.mu.Unlock()
	}
	f, err := conform.Bind(interfaces.Storage, "rookery.storage", map[string]session.Handler{
		"Storage.get": session.HandlerFunc(func(ctx context.Context, call *session.ServerCall) (any, error) {
			record(ctx, call)
			in, _ := call.Input()
			k, _ := t.Fields("StorageKey", in)
			st.mu.Lock()
			v, ok := st.vals[sval.String(k, "key")]
			st.mu.Unlock()
			if !ok {
				return nil, nil
			}
			return t.MustStruct("Entry", map[string]any{"key": k["key"], "value": v, "revision": uint64(1),
				"updatedAt": time.Now()}), nil
		}),
		"Storage.set": session.HandlerFunc(func(ctx context.Context, call *session.ServerCall) (any, error) {
			record(ctx, call)
			in, _ := call.Input()
			m, _ := t.Fields("StorageSet", in)
			k, _ := t.Fields("StorageKey", m["key"])
			st.mu.Lock()
			st.vals[sval.String(k, "key")] = m["value"]
			st.mu.Unlock()
			return uint64(1), nil
		}),
	})
	if err != nil {
		panic(err)
	}
	return f
}

type progress struct {
	mu    sync.Mutex
	notes []string
	lines []string
}

func (p *progress) Job() api.Job { return api.Job{Kind: "echo.build"} }
func (p *progress) Log(_ context.Context, lines ...api.LogLine) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range lines {
		p.lines = append(p.lines, l.Text)
	}
	return nil
}
func (p *progress) Progress(_ context.Context, pr api.Progress) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notes = append(p.notes, pr.Note)
	return nil
}

func start(t *testing.T, st *storage) (*exthost.Host, context.CancelFunc, chan error) {
	t.Helper()
	main := filepath.Join(repo(t), "host", "src", "main.ts")
	h := exthost.New(exthost.Options{
		Command: exthost.SourceCommand(bun(t), main),
		Facets: func(caller func(context.Context, *session.ServerCall) api.Actor) ([]*node.Facet, error) {
			return []*node.Facet{st.facet(caller)}, nil
		},
		OnHandle: func(plugin string, k exthost.JobKind) error {
			st.mu.Lock()
			st.kinds = append(st.kinds, plugin+"/"+k.Kind)
			st.mu.Unlock()
			return nil
		},
		Backoff: 100 * time.Millisecond,
		Grace:   2 * time.Second,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the host did not stop")
		}
	})
	return h, cancel, done
}

// call makes a unary call by name: in holds the input struct's fields,
// a field of type Value as an api value; the output is a struct's fields
// the same way, or a value.
func call(ctx context.Context, s *session.Session, facet, method string, in map[string]any, md wire.Metadata) (any, error) {
	f := s.PeerFacet(facet)
	if f == nil {
		return nil, session.Errorf(status.Unimplemented, "no facet %s", facet)
	}
	m, err := node.MethodByName(f, method)
	if err != nil {
		return nil, err
	}
	t := sval.New(f)
	input, err := typedIn(t, m.Input, in)
	if err != nil {
		return nil, err
	}
	cc, err := s.Call(ctx, f.ID, m.ID, input, &session.CallOptions{Metadata: md})
	if err != nil {
		return nil, err
	}
	out, err := cc.Response(ctx)
	if err != nil {
		return nil, err
	}
	return typedOut(t, m.Output, out)
}

func isValue(r schema.TypeRef) bool { return r.Kind == schema.RefNamed && r.ID == 79 }

func typedIn(t *sval.Types, r schema.TypeRef, in map[string]any) (any, error) {
	td := t.Facet().Type(r.ID)
	if r.Kind != schema.RefNamed || td == nil {
		return nil, nil
	}
	fields := map[string]any{}
	for k, v := range in {
		for _, fd := range td.Fields {
			if fd.Name == k && isValue(fd.Type) {
				v = sval.ValueOut(t, v)
			}
		}
		fields[k] = v
	}
	return t.Struct(td.Name, fields)
}

func typedOut(t *sval.Types, r schema.TypeRef, v any) (any, error) {
	if isValue(r) {
		return sval.ValueIn(t, v)
	}
	td := t.Facet().Type(r.ID)
	if r.Kind != schema.RefNamed || td == nil || td.Kind != schema.KindStruct {
		return v, nil
	}
	m, err := t.Fields(td.Name, v)
	if err != nil {
		return nil, err
	}
	out := api.Values{}
	for _, fd := range td.Fields {
		if x, ok := m[fd.Name]; ok {
			if out[fd.Name], err = typedOut(t, fd.Type, x); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func activate(ctx context.Context, t *testing.T, h *exthost.Host, s *session.Session, plugin string, manifest map[string]any) []string {
	t.Helper()
	f := s.PeerFacet(exthost.ExtFacet)
	if f == nil {
		t.Fatal("the host publishes no rookery.ext")
	}
	m, _ := node.MethodByName(f, "activate")
	ty := sval.New(f)
	conform.AssertImplements(t, f, interfaces.Ext)
	manifest["id"], manifest["name"], manifest["version"] = plugin, plugin, "1.0.0"
	manifest["entry"] = map[string]any{"definition": "plugin.ts", "server": "host.ts"}
	mj, _ := json.Marshal(manifest)
	token, _ := h.Tokens().Issue(exthost.Grant{Plugin: plugin, Permissions: []string{"jobs", "storage"}})
	in := ty.MustStruct("Activate", map[string]any{"plugin": plugin,
		"dir": filepath.Join(repo(t), "host", "test", "fixtures", plugin), "manifest": string(mj), "token": token})
	out, err := s.Unary(ctx, f.ID, m.ID, in, nil)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	fs, _ := ty.Fields("Activated", out)
	var names []string
	for _, n := range sval.List(fs, "facets") {
		names = append(names, n.(string))
	}
	return names
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestHostRelaysAndResolvesTokens(t *testing.T) {
	st := &storage{vals: map[string]any{}}
	h, _, _ := start(t, st)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := h.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := activate(ctx, t, h, s, "echo", map[string]any{}); strings.Join(got, ",") != "rookery.p.echo,rookery.p.echo.greeter" {
		t.Fatalf("facets %v", got)
	}
	eventually(t, "rookery.p.echo", func() bool { return s.PeerFacet("rookery.p.echo") != nil })

	inv, revoke := h.Tokens().Issue(exthost.Grant{Plugin: "echo", Permissions: []string{"jobs", "storage"}, Principal: "user:ada"})
	defer revoke()
	md := wire.Metadata{}
	exthost.SetText(md, exthost.TokenKey, inv)
	exthost.SetText(md, exthost.PrincipalKey, "user:ada")
	out, err := call(ctx, s, "rookery.p.echo", "greet", map[string]any{"name": "Ada"}, md)
	if err != nil {
		t.Fatal(err)
	}
	if m := out.(api.Values); m["greeting"] != "Hello, Ada" || m["as"] != "ada" {
		t.Fatalf("greet: %v", out)
	}

	// The plugin's storage call carries its own token, which Go reads as
	// the plugin serving no one.
	if _, err := call(ctx, s, "rookery.p.echo", "remember", map[string]any{"value": "x"}, md); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	actors := append([]api.Actor(nil), st.actors...)
	st.mu.Unlock()
	if len(actors) != 2 || !reflect.DeepEqual(actors[0], api.Actor{Plugin: "echo", Permissions: []string{"jobs", "storage"}}) {
		t.Fatalf("storage actors %v", actors)
	}
	st.mu.Lock()
	if strings.Join(st.kinds, ",") != "echo/echo.build" {
		t.Errorf("handled kinds %v", st.kinds)
	}
	st.mu.Unlock()

	// A job's progress and log go to its run, by the job's token.
	run := &progress{}
	jt, _ := h.Tokens().Issue(exthost.Grant{Plugin: "echo", Permissions: []string{"jobs", "storage"}, Job: run})
	f := s.PeerFacet(exthost.ExtFacet)
	ty := sval.New(f)
	m, _ := node.MethodByName(f, "job")
	res, err := s.Unary(ctx, f.ID, m.ID, ty.MustStruct("JobCall", map[string]any{"plugin": "echo", "kind": "echo.build",
		"id": value.UUID{1}, "attempt": uint64(1), "maxAttempts": uint64(3), "params": sval.ValuesOut(ty, api.Values{"n": int64(21)}),
		"token": jt}), nil)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := sval.ValueIn(ty, res)
	if v.(api.Values)["built"] != int64(42) {
		t.Fatalf("job: %v", v)
	}
	run.mu.Lock()
	if strings.Join(run.notes, ",") != "halfway" || strings.Join(run.lines, ",") != "building 21" {
		t.Errorf("progress %v, log %v", run.notes, run.lines)
	}
	run.mu.Unlock()
}

func TestHostRestartsAfterItEnds(t *testing.T) {
	h, _, _ := start(t, &storage{vals: map[string]any{}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := h.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	changed := h.Changed()
	s.Close(status.Internal, "test")
	<-changed
	s2, err := h.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s2 == s {
		t.Fatal("the same session after it ended")
	}
	if s2.PeerFacet(exthost.ExtFacet) == nil {
		t.Fatal("the new host publishes no rookery.ext")
	}
}

func TestBundleRuns(t *testing.T) {
	b := bun(t)
	st := &storage{vals: map[string]any{}}
	h := exthost.New(exthost.Options{Command: exthost.BundleCommand(b, t.TempDir()), Grace: time.Second,
		Facets: func(caller func(context.Context, *session.ServerCall) api.Actor) ([]*node.Facet, error) {
			return []*node.Facet{st.facet(caller)}, nil
		},
		OnHandle: func(string, exthost.JobKind) error { return nil }})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	wctx, wcancel := context.WithTimeout(ctx, 20*time.Second)
	defer wcancel()
	s, err := h.Session(wctx)
	if err != nil {
		t.Fatal(err)
	}
	// A plugin's server half runs on the bundle's own SDK.
	activate(wctx, t, h, s, "echo", map[string]any{})
	eventually(t, "rookery.p.echo", func() bool { return s.PeerFacet("rookery.p.echo") != nil })
	inv, revoke := h.Tokens().Issue(exthost.Grant{Plugin: "echo", Permissions: []string{"jobs", "storage"}, Principal: "user:ada"})
	defer revoke()
	md := wire.Metadata{}
	exthost.SetText(md, exthost.TokenKey, inv)
	if out, err := call(wctx, s, "rookery.p.echo", "greet", map[string]any{"name": "Ada"}, md); err != nil || out.(api.Values)["greeting"] != "Hello, Ada" {
		t.Fatalf("greet: %v, %v", out, err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the host did not stop")
	}
}

func TestBundleIsBuilt(t *testing.T) {
	if _, err := os.Stat(filepath.Join(repo(t), "platform", "exthost", "bundle", "main.js")); err != nil {
		t.Fatal("no bundle: run make host-bundle")
	}
}

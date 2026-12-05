package plugins_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/aiviarium/rookery/interfaces/idl"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/rookery/platform/plugins"
)

// records is a plugins.Store that only lists.
type records []plugins.Record

func (r records) List(context.Context) ([]plugins.Record, error) { return r, nil }
func (records) Get(context.Context, string) (plugins.Record, error) {
	return plugins.Record{}, api.ErrNotFound
}
func (records) Put(context.Context, plugins.Record) error                    { return nil }
func (records) Delete(context.Context, string) error                         { return nil }
func (records) SetProblem(context.Context, string, string) error             { return nil }
func (records) Key(context.Context, string) ([]byte, bool, error)            { return nil, false, nil }
func (records) AddKey(_ context.Context, _ string, b []byte) ([]byte, error) { return b, nil }
func (records) Interfaces(context.Context, string) ([][]byte, error)         { return nil, nil }
func (records) AddInterfaces(context.Context, string, [][]byte) error        { return nil }
func (records) Save(context.Context, plugins.Record, [][]byte) error         { return nil }

func bringing(t *testing.T, id string, enabled bool, docs ...[]byte) plugins.Record {
	t.Helper()
	d := &plugindef.Definition{}
	for i, doc := range docs {
		d.Interfaces = append(d.Interfaces, plugindef.InterfaceDoc{File: "interfaces/" + string(rune('a'+i)) + ".cbor", Document: doc})
	}
	b, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	m := `{"id":"` + id + `","name":"Demo","version":"1.0.0","entry":{"definition":"plugin.ts"}}`
	return plugins.Record{ID: id, Version: "1.0.0", Manifest: []byte(m), Definition: b, Enabled: enabled}
}

func documentVersion(t *testing.T, name, version string) []byte {
	t.Helper()
	b := idl.New(name, version)
	b.Service(0, "Demo", "A demo.").Method(0, "ping", idl.Unit, idl.Unit, "Answers.")
	i, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	enc, err := i.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

func document(t *testing.T, name string) []byte { return documentVersion(t, name, "1.0.0") }

// The hub holds the interface documents of the enabled plugins, each once.
func TestManagerInterfaces(t *testing.T) {
	agents, boards, notes := document(t, "demo.agents"), document(t, "demo.boards"), document(t, "demo.notes")
	m := plugins.New(plugins.Options{Store: records{
		bringing(t, "second", true, boards, agents),
		bringing(t, "first", true, agents),
		bringing(t, "off", false, notes),
		{ID: "broken", Enabled: true, Manifest: []byte("{"), Definition: []byte{0x01}},
	}})
	got, err := m.Interfaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !bytes.Equal(got[0], agents) || !bytes.Equal(got[1], boards) {
		t.Fatalf("the hub would hold %d documents", len(got))
	}
}

func TestUpgradedPluginKeepsPreviousInterfaces(t *testing.T) {
	ctx := context.Background()
	st := plugins.NewMemoryStore()
	m := plugins.New(plugins.Options{Store: st})

	v1 := documentVersion(t, "demo.svc", "1.0.0")
	v2 := documentVersion(t, "demo.svc", "2.0.0")
	extra := documentVersion(t, "demo.extra", "1.0.0")

	install := func(version string, docs ...[]byte) {
		t.Helper()
		def := &plugindef.Definition{}
		for i, doc := range docs {
			def.Interfaces = append(def.Interfaces, plugindef.InterfaceDoc{
				File:     "interfaces/" + string(rune('a'+i)) + ".cbor",
				Document: doc,
			})
		}
		if _, err := def.Encode(); err != nil {
			t.Fatal(err)
		}
		raw := `{"id":"demo","name":"Demo","version":"` + version + `","entry":{"definition":"plugin.ts"}}`
		man, err := plugindef.ParseManifest([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.Install(ctx, plugins.Install{Manifest: man, Definition: def}); err != nil {
			t.Fatal(err)
		}
	}

	install("1.0.0", v1, extra)
	install("2.0.0", v2)

	got, err := m.Interfaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !bytes.Equal(got[0], v1) || !bytes.Equal(got[1], extra) || !bytes.Equal(got[2], v2) {
		t.Fatalf("after upgrade got %d interfaces, want [v1 extra v2]", len(got))
	}

	// Disabling hides all of the plugin's documents; re-enabling restores history.
	if _, err := m.SetEnabled(ctx, "demo", false); err != nil {
		t.Fatal(err)
	}
	if got, err := m.Interfaces(ctx); err != nil || len(got) != 0 {
		t.Fatalf("while disabled: got=%d err=%v", len(got), err)
	}
	if _, err := m.SetEnabled(ctx, "demo", true); err != nil {
		t.Fatal(err)
	}
	if got, err := m.Interfaces(ctx); err != nil || len(got) != 3 {
		t.Fatalf("after re-enable: got=%d err=%v", len(got), err)
	}

	// Uninstalling drops the plugin's interface history; a fresh install starts clean.
	if err := m.Uninstall(ctx, "demo", false); err != nil {
		t.Fatal(err)
	}
	if hist, err := st.Interfaces(ctx, "demo"); err != nil || len(hist) != 0 {
		t.Fatalf("after uninstall history=%d err=%v", len(hist), err)
	}
	if got, err := m.Interfaces(ctx); err != nil || len(got) != 0 {
		t.Fatalf("after uninstall: got=%d err=%v", len(got), err)
	}
	install("2.0.0", v2)
	if got, err := m.Interfaces(ctx); err != nil || len(got) != 1 || !bytes.Equal(got[0], v2) {
		t.Fatalf("after fresh install: got=%d err=%v", len(got), err)
	}
}

type failingSaveStore struct{ plugins.Store }

func (failingSaveStore) Save(context.Context, plugins.Record, [][]byte) error {
	return errors.New("save failed")
}

func TestUpgradeSaveFailureKeepsPreviousRecord(t *testing.T) {
	ctx := context.Background()
	st := plugins.NewMemoryStore()
	v1 := documentVersion(t, "demo.svc", "1.0.0")
	v2 := documentVersion(t, "demo.svc", "2.0.0")
	def1 := &plugindef.Definition{Interfaces: []plugindef.InterfaceDoc{{File: "interfaces/a.cbor", Document: v1}}}
	if _, err := def1.Encode(); err != nil {
		t.Fatal(err)
	}
	man1, _ := plugindef.ParseManifest([]byte(`{"id":"demo","name":"Demo","version":"1.0.0","entry":{"definition":"plugin.ts"}}`))
	if _, err := plugins.New(plugins.Options{Store: st}).Install(ctx, plugins.Install{Manifest: man1, Definition: def1}); err != nil {
		t.Fatal(err)
	}

	def2 := &plugindef.Definition{Interfaces: []plugindef.InterfaceDoc{{File: "interfaces/a.cbor", Document: v2}}}
	if _, err := def2.Encode(); err != nil {
		t.Fatal(err)
	}
	man2, _ := plugindef.ParseManifest([]byte(`{"id":"demo","name":"Demo","version":"2.0.0","entry":{"definition":"plugin.ts"}}`))
	mFail := plugins.New(plugins.Options{Store: failingSaveStore{st}})
	if _, err := mFail.Install(ctx, plugins.Install{Manifest: man2, Definition: def2}); err == nil {
		t.Fatal("expected Save error to fail upgrade")
	}
	rec, err := st.Get(ctx, "demo")
	if err != nil || rec.Version != "1.0.0" {
		t.Fatalf("previous record lost on failed Save: rec=%+v err=%v", rec, err)
	}
	if got, err := mFail.Interfaces(ctx); err != nil || len(got) != 1 || !bytes.Equal(got[0], v1) {
		t.Fatalf("previous interfaces altered on failed Save: got=%d err=%v", len(got), err)
	}
}

func TestManagerInstallRefusesIncompatibleRookery(t *testing.T) {
	ctx := context.Background()
	st := plugins.NewMemoryStore()
	m := plugins.New(plugins.Options{Store: st})
	raw := []byte(`{"id":"future","name":"Future","version":"1.0.0","requires":{"rookery":">=2.0.0","capabilities":["plugin-v2"]},"entry":{"definition":"plugin.ts"}}`)
	man, err := plugindef.ParseManifestSyntax(raw)
	if err != nil {
		t.Fatal(err)
	}
	def := &plugindef.Definition{}
	if _, err := def.Encode(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(ctx, plugins.Install{Manifest: man, Definition: def}); err == nil {
		t.Fatal("expected Manager.Install to refuse incompatible manifest")
	}
	if recs, err := st.List(ctx); err != nil || len(recs) != 0 {
		t.Fatalf("refused install wrote record: %+v %v", recs, err)
	}
}

package plugins_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/rookery/platform/plugins"
	"github.com/aiviarium/rookery/platform/seal"
)

func hostlessManifest(t *testing.T, id, entry string) *plugindef.Manifest {
	t.Helper()
	m, err := plugindef.ParseManifest([]byte(`{"id":"` + id + `","name":"X","version":"1.0.0","entry":{"definition":"plugin.ts"` + entry + `}}`))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Without an extension host the manager keeps records, builds and signs
// client halves, and counts a plugin with no server half as running; a
// plugin with a server half is refused.
func TestHostlessManager(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st := plugins.NewMemoryStore()
	key, err := seal.ParseKey(seal.Generate())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := plugins.NewSigner(ctx, st, key)
	if err != nil {
		t.Fatal(err)
	}
	modules := t.TempDir()
	m := plugins.New(plugins.Options{Store: st, Signer: signer, ModulesDir: modules})
	if m.ServerRuntime() {
		t.Fatal("a manager without a host has a server-side runtime")
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "client.js"), []byte("export default {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	man := hostlessManifest(t, "board", `,"client":"client.js"`)
	if _, err := m.Install(ctx, plugins.Install{Dir: dir, Manifest: man, Definition: &plugindef.Definition{}}); err != nil {
		t.Fatal(err)
	}
	if m.ModuleOf("board") == nil {
		t.Fatal("the client half is not signed and served")
	}
	if got := m.Active(); !slices.Equal(got, []string{"board"}) {
		t.Fatalf("active after install: %v", got)
	}
	if _, err := m.SetEnabled(ctx, "board", false); err != nil || len(m.Active()) != 0 {
		t.Fatalf("active after disable: %v, %v", m.Active(), err)
	}
	if _, err := m.SetEnabled(ctx, "board", true); err != nil || len(m.Active()) != 1 {
		t.Fatalf("active after enable: %v, %v", m.Active(), err)
	}

	// A server half is refused, with the reason and the message.
	srv := hostlessManifest(t, "sync", `,"server":"host.ts"`)
	_, err = m.Install(ctx, plugins.Install{Dir: t.TempDir(), Manifest: srv, Definition: &plugindef.Definition{}})
	var f *api.FailureError
	if !errors.As(err, &f) || f.Failure.Reason != plugins.ServerRuntimeOffReason || f.Failure.Message != plugins.ServerRuntimeOffMessage("sync") {
		t.Fatalf("a plugin with a server half: %v", err)
	}
	if _, err := st.Get(ctx, "sync"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("a refused plugin left a record: %v", err)
	}

	if err := m.Uninstall(ctx, "board", false); err != nil || len(m.Active()) != 0 {
		t.Fatalf("uninstall: %v, %v", m.Active(), err)
	}
}

// Run on a host-less manager gives a record that has a server half its Problem
// and leaves it inactive, and counts the others as running.
func TestHostlessRunMarksServerHalves(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st := plugins.NewMemoryStore()
	put := func(id, entry string) {
		man := hostlessManifest(t, id, entry)
		if err := st.Put(ctx, plugins.Record{ID: id, Version: "1.0.0", Manifest: man.Raw, Dir: t.TempDir(), Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	put("sync", `,"server":"host.ts"`)
	put("plain", ``)
	m := plugins.New(plugins.Options{Store: st})
	done := make(chan error, 1)
	rctx, stop := context.WithCancel(ctx)
	go func() { done <- m.Run(rctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		r, err := st.Get(ctx, "sync")
		if err == nil && r.Problem == plugins.ServerRuntimeOffMessage("sync") && slices.Equal(m.Active(), []string{"plain"}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sync's problem %q, active %v", r.Problem, m.Active())
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

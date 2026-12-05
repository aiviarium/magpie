package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/session"

	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/rookery/platform/seal"
)

type failingPart struct {
	fail error
}

func (p *failingPart) Install(context.Context, Installing) error { return p.fail }
func (p *failingPart) Uninstall(context.Context, string, bool) error {
	return nil
}

type failSaveStore struct {
	Store
	fail error
}

func (s *failSaveStore) Save(context.Context, Record, [][]byte) error {
	if s.fail != nil {
		return s.fail
	}
	return s.Store.Save(context.Background(), Record{}, nil)
}

func TestFailedInstallDoesNotLeaveModuleInMemory(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	key, err := seal.ParseKey(seal.Generate())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := NewSigner(ctx, st, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "client.js"), []byte("export default 1;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	man, err := plugindef.ParseManifest([]byte(`{"id":"demo","name":"Demo","version":"1.0.0","entry":{"definition":"plugin.ts","client":"client.js"}}`))
	if err != nil {
		t.Fatal(err)
	}
	def := &plugindef.Definition{}
	if _, err := def.Encode(); err != nil {
		t.Fatal(err)
	}

	part := &failingPart{fail: errors.New("part failed")}
	m := New(Options{
		Store:      st,
		Parts:      []Part{part},
		Signer:     signer,
		WebKeys:    true,
		ModulesDir: t.TempDir(),
	})

	if _, err := m.Install(ctx, Install{Dir: dir, Manifest: man, Definition: def}); err == nil {
		t.Fatal("expected Install to fail when Part.Install fails")
	}
	if got := m.ModuleOf("demo"); got != nil {
		t.Fatalf("failed Part.Install left module in memory: %+v", got)
	}
	if ext, err := m.WebExtension(ctx); err != nil || ext != nil {
		t.Fatalf("failed Part.Install leaked WebExtension: ext=%x err=%v", ext, err)
	}

	// Failing Store.Save also leaves m.modules clean.
	part.fail = nil
	fs := &failSaveStore{Store: st, fail: errors.New("save failed")}
	mSave := New(Options{
		Store:      fs,
		Parts:      []Part{part},
		Signer:     signer,
		WebKeys:    true,
		ModulesDir: t.TempDir(),
	})
	if _, err := mSave.Install(ctx, Install{Dir: dir, Manifest: man, Definition: def}); err == nil {
		t.Fatal("expected Install to fail when Store.Save fails")
	}
	if got := mSave.ModuleOf("demo"); got != nil {
		t.Fatalf("failed Store.Save left module in memory: %+v", got)
	}
	if ext, err := mSave.WebExtension(ctx); err != nil || ext != nil {
		t.Fatalf("failed Store.Save leaked WebExtension: ext=%x err=%v", ext, err)
	}

	// Once install succeeds, the module is recorded.
	if _, err := m.Install(ctx, Install{Dir: dir, Manifest: man, Definition: def}); err != nil {
		t.Fatalf("succeeding Install failed: %v", err)
	}
	if m.ModuleOf("demo") == nil {
		t.Fatal("ModuleOf is nil after successful Install")
	}
	if ext, err := m.WebExtension(ctx); err != nil || len(ext) == 0 {
		t.Fatalf("WebExtension missing after successful Install: ext=%x err=%v", ext, err)
	}
}

type fakeRestartTimer struct {
	mu      sync.Mutex
	delay   time.Duration
	fn      func()
	stopped bool
	fired   bool
}

func (t *fakeRestartTimer) Stop() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped || t.fired {
		return false
	}
	t.stopped = true
	return true
}

func (t *fakeRestartTimer) fire() {
	t.mu.Lock()
	if t.stopped || t.fired {
		t.mu.Unlock()
		return
	}
	t.fired = true
	fn := t.fn
	t.mu.Unlock()
	fn()
}

type ctxRecordingStore struct {
	Store
	mu   sync.Mutex
	ctxs []context.Context
}

func (s *ctxRecordingStore) Get(ctx context.Context, id string) (Record, error) {
	s.mu.Lock()
	s.ctxs = append(s.ctxs, ctx)
	s.mu.Unlock()
	return s.Store.Get(ctx, id)
}

func TestExitedSlidingRestartWindow(t *testing.T) {
	ctx := context.Background()
	st := NewMemoryStore()
	manRaw := []byte(`{"id":"demo","name":"Demo","version":"1.0.0","entry":{"definition":"plugin.ts","server":"server.ts"}}`)
	man, err := plugindef.ParseManifest(manRaw)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(ctx, Record{ID: "demo", Version: "1.0.0", Manifest: manRaw, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var timers []*fakeRestartTimer
	m := New(Options{
		Store:         st,
		Now:           func() time.Time { return now },
		RestartWindow: 10 * time.Minute,
	})
	m.afterFunc = func(d time.Duration, fn func()) timer {
		ft := &fakeRestartTimer{delay: d, fn: fn}
		timers = append(timers, ft)
		return ft
	}
	dummySess := &session.Session{}
	activateDummy := func() {
		m.mu.Lock()
		m.session = dummySess
		m.active["demo"] = &running{manifest: man}
		m.mu.Unlock()
	}

	// Five crashes inside the window are each scheduled without marking a problem.
	for i := 0; i < 5; i++ {
		activateDummy()
		m.Exited("demo", "crashed")
		now = now.Add(time.Minute)
	}
	rec, err := st.Get(ctx, "demo")
	if err != nil || rec.Problem != "" {
		t.Fatalf("unexpected failure within 5 crashes: %+v err=%v", rec, err)
	}
	if len(timers) != 5 {
		t.Fatalf("expected 5 scheduled restarts, got %d", len(timers))
	}

	// Advancing past the sliding window expires earlier crashes so the count resets.
	now = now.Add(11 * time.Minute)
	activateDummy()
	m.Exited("demo", "crashed after healthy uptime")
	rec, err = st.Get(ctx, "demo")
	if err != nil || rec.Problem != "" {
		t.Fatalf("crash after healthy uptime should reset sliding window: %+v err=%v", rec, err)
	}
	if len(timers) != 6 || timers[5].delay != time.Second {
		t.Fatalf("expected reset backoff of 1s for crash #1 in new window, got timers=%+v", timers[len(timers)-1].delay)
	}

	// Six crashes within one window record the failure.
	for i := 0; i < 5; i++ {
		activateDummy()
		m.Exited("demo", "crash loop")
	}
	rec, err = st.Get(ctx, "demo")
	if err != nil || rec.Problem == "" {
		t.Fatalf("expected Problem set on 6th crash within window, got %+v err=%v", rec, err)
	}
}

func TestExitedRestartTimerStopsAndUsesManagerContextOnClose(t *testing.T) {
	ctx := context.Background()
	base := NewMemoryStore()
	st := &ctxRecordingStore{Store: base}
	manRaw := []byte(`{"id":"demo","name":"Demo","version":"1.0.0","entry":{"definition":"plugin.ts","server":"server.ts"}}`)
	man, err := plugindef.ParseManifest(manRaw)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(ctx, Record{ID: "demo", Version: "1.0.0", Manifest: manRaw, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	var timers []*fakeRestartTimer
	m := New(Options{Store: st})
	m.afterFunc = func(d time.Duration, fn func()) timer {
		ft := &fakeRestartTimer{delay: d, fn: fn}
		timers = append(timers, ft)
		return ft
	}
	m.mu.Lock()
	m.session = &session.Session{}
	m.active["demo"] = &running{manifest: man}
	m.mu.Unlock()

	m.Exited("demo", "boom")
	if len(timers) != 1 {
		t.Fatalf("expected 1 scheduled timer, got %d", len(timers))
	}

	// Close stops pending timers and cancels the manager's context.
	m.Close()
	if !timers[0].stopped {
		t.Fatal("Close did not stop pending restart timer")
	}
	if m.ctx.Err() == nil {
		t.Fatal("Close did not cancel Manager context")
	}
	// Even if a callback raced with Stop, it exits before touching the store.
	timers[0].mu.Lock()
	fn := timers[0].fn
	timers[0].mu.Unlock()
	fn()
	st.mu.Lock()
	nGet := len(st.ctxs)
	st.mu.Unlock()
	if nGet != 0 {
		t.Fatalf("stopped timer still queried Store (%d calls)", nGet)
	}

	// Before Close, a firing restart uses the manager's cancellable context,
	// never context.Background().
	base2 := NewMemoryStore()
	noSrvRaw := []byte(`{"id":"demo","name":"Demo","version":"1.0.0","entry":{"definition":"plugin.ts"}}`)
	noSrvMan, err := plugindef.ParseManifest(noSrvRaw)
	if err != nil {
		t.Fatal(err)
	}
	if err := base2.Put(ctx, Record{ID: "demo", Version: "1.0.0", Manifest: noSrvRaw, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	st2 := &ctxRecordingStore{Store: base2}
	var timers2 []*fakeRestartTimer
	m2 := New(Options{Store: st2})
	m2.afterFunc = func(d time.Duration, fn func()) timer {
		ft := &fakeRestartTimer{delay: d, fn: fn}
		timers2 = append(timers2, ft)
		return ft
	}
	m2.mu.Lock()
	m2.session = &session.Session{}
	m2.active["demo"] = &running{manifest: noSrvMan}
	m2.mu.Unlock()
	m2.Exited("demo", "once")
	timers2[0].fire()
	st2.mu.Lock()
	ctxs := append([]context.Context(nil), st2.ctxs...)
	st2.mu.Unlock()
	if len(ctxs) != 1 || ctxs[0].Done() == nil {
		t.Fatalf("restart timer did not use cancellable manager context: %+v", ctxs)
	}
	m2.Close()
	select {
	case <-ctxs[0].Done():
	default:
		t.Fatal("captured restart context was not cancelled by Manager.Close")
	}
}

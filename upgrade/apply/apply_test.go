package apply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/magpie/install"
	"github.com/aiviarium/magpie/release"
	"github.com/aiviarium/magpie/upgrade"
)

// program is a stand-in for the magpie program: a script that says its
// version.
func program(version string) []byte { return []byte("#!/bin/sh\necho magpie " + version + "\n") }

// mirror is a release source with a folder for each release.
type mirror struct {
	srv    *httptest.Server
	mu     sync.Mutex
	latest string
	// files by release and name; sums are made from them unless told.
	files map[string]map[string][]byte
	sums  map[string]string
	// sigs are the SHA256SUMS.sig of a release, when it has one.
	sigs map[string][]byte
}

func newMirror(t *testing.T) *mirror {
	m := &mirror{latest: "v1.1.0", files: map[string]map[string][]byte{}, sums: map[string]string{}, sigs: map[string][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/latest", func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		_, _ = w.Write([]byte(m.latest))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		tag, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if name == "SHA256SUMS" {
			var b strings.Builder
			for n, data := range m.files[tag] {
				sum := sha256.Sum256(data)
				got := hex.EncodeToString(sum[:])
				if bad, ok := m.sums[tag+"/"+n]; ok {
					got = bad
				}
				fmt.Fprintf(&b, "%s  %s\n", got, n)
			}
			_, _ = w.Write([]byte(b.String()))
			return
		}
		if sig, ok := m.sigs[tag]; ok && name == "SHA256SUMS.sig" {
			_, _ = w.Write(sig)
			return
		}
		if data, ok := m.files[tag][name]; ok {
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mirror) release(tag string, files map[string][]byte) { m.files[tag] = files }

// fakeSystem runs systemctl as a log, and everything else for real.
type fakeSystem struct {
	mu   sync.Mutex
	cmds []string
	// failRestart makes restarting that unit fail.
	failRestart string
}

func (f *fakeSystem) Run(ctx context.Context, in io.Reader, name string, args ...string) ([]byte, error) {
	if name != "systemctl" && name != "docker" {
		return install.Exec{}.Run(ctx, in, name, args...)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == "docker" {
		f.cmds = append(f.cmds, "docker "+args[0]+" "+args[len(args)-1])
		if args[0] == "cp" && !strings.Contains(args[2], ":") {
			return nil, os.WriteFile(args[2], []byte("a dump"), 0o600)
		}
		return nil, nil
	}
	f.cmds = append(f.cmds, strings.Join(args, " "))
	if len(args) == 2 && args[0] == "restart" && args[1] == f.failRestart {
		return nil, errors.New("unit failed")
	}
	if args[0] == "is-active" {
		return []byte("active\n"), nil
	}
	return nil, nil
}

func (f *fakeSystem) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cmds...)
}

type world struct {
	l   upgrade.Layout
	m   *mirror
	sys *fakeSystem
	// running is the version the server runs now, as health sees it.
	running string
	refresh int
}

func newWorld(t *testing.T) *world {
	root := t.TempDir()
	w := &world{m: newMirror(t), sys: &fakeSystem{}, running: "1.0.0"}
	w.l = upgrade.Layout{Binary: filepath.Join(root, "bin", "magpie"), Previous: filepath.Join(root, "bin", "magpie.previous"), Dir: filepath.Join(root, "upgrade"), RequestDir: filepath.Join(root, "upgrade", "request"), ServerFile: filepath.Join(root, "etc", "server.json"),
		UnitDir: filepath.Join(root, "units"), Socket: filepath.Join(root, "magpie.sock")}
	write := func(p string, b []byte, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, mode); err != nil {
			t.Fatal(err)
		}
	}
	write(w.l.Binary, program("1.0.0"), 0o755)
	write(w.l.ServerFile, []byte(`{"dataDir":"/d"}`), 0o644)
	for _, u := range []string{install.HubUnit, install.ServeUnit} {
		write(filepath.Join(w.l.UnitDir, u), []byte("unit "+u+" of 1.0.0"), 0o644)
	}
	w.m.release("v1.1.0", map[string][]byte{"magpie-linux-amd64": program("1.1.0"), "magpie-linux-arm64": program("1.1.0")})
	return w
}

func (w *world) options(req upgrade.Request) Options {
	return Options{Layout: w.l, Source: release.Source{URL: w.m.srv.URL}, System: w.sys, Version: "1.0.0", Request: req, OS: "linux", Arch: "amd64",
		HealthTimeout: 300 * time.Millisecond, HealthEvery: time.Millisecond,
		Healthy: func(_ context.Context, version string) error {
			if version != w.running {
				return fmt.Errorf("magpie serve runs %s", w.running)
			}
			return nil
		},
		Refresh: func(context.Context) error {
			w.refresh++
			// The new program writes a unit of its own.
			return os.WriteFile(filepath.Join(w.l.UnitDir, install.HubUnit), []byte("unit of 1.1.0"), 0o644)
		}}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpgradeToTheNewestRelease(t *testing.T) {
	w := newWorld(t)
	o := w.options(upgrade.Request{ID: "a1", Job: "j1"})
	o.Refresh = func(ctx context.Context) error {
		w.refresh++
		// The server runs the new version once it is restarted.
		w.running = "1.1.0"
		return nil
	}
	var logged []string
	o.Log = func(_, text string) { logged = append(logged, text) }
	st, err := Apply(context.Background(), o)
	if err != nil || st.State != upgrade.Done || st.From != "1.0.0" || st.To != "1.1.0" || st.ID != "a1" || st.Job != "j1" {
		t.Fatalf("%+v %v\n%s", st, err, strings.Join(logged, "\n"))
	}
	if string(program("1.1.0")) != read(t, w.l.Binary) || string(program("1.0.0")) != read(t, w.l.Previous) {
		t.Fatal("the program is not the release's, or the one before is not kept")
	}
	if got := w.sys.commands(); strings.Join(got, "|") != "restart "+install.HubUnit+"|restart "+install.ServeUnit {
		t.Fatalf("systemctl: %v", got)
	}
	if w.refresh != 1 || read(t, filepath.Join(w.l.BeforeDir(), "server.json")) != `{"dataDir":"/d"}` {
		t.Fatal("the new program was not refreshed, or server.json was not kept")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(w.l.Binary), ".magpie-*.new.*")); len(left) > 0 {
		t.Fatalf("left over: %v", left)
	}
	// What magpie serve reads: the state, and the log it streams.
	c := upgrade.Channel{L: w.l}
	s, err := c.State()
	if err != nil || s == nil || s.State != upgrade.Done || !s.Ended() {
		t.Fatalf("state: %+v %v", s, err)
	}
	lines, next, err := c.Lines(0)
	if err != nil || len(lines) != len(logged) || next == 0 {
		t.Fatalf("log: %d lines for %d logged, %v", len(lines), len(logged), err)
	}
	more, same, _ := c.Lines(next)
	if len(more) != 0 || same != next {
		t.Fatalf("a second read from the end: %v %d", more, same)
	}
}

func TestAnUpgradeThatDoesNotComeUpRollsBack(t *testing.T) {
	w := newWorld(t)
	// The server never runs 1.1.0: health says 1.0.0 whatever is asked.
	st, err := Apply(context.Background(), w.options(upgrade.Request{}))
	if err != nil || st.State != upgrade.RolledBack || !strings.Contains(st.Message, "within") {
		t.Fatalf("%+v %v", st, err)
	}
	if read(t, w.l.Binary) != string(program("1.0.0")) {
		t.Fatal("the old program is not back")
	}
	if read(t, filepath.Join(w.l.UnitDir, install.HubUnit)) != "unit "+install.HubUnit+" of 1.0.0" {
		t.Fatal("the unit the new program wrote is still there")
	}
	// Restarted on the new program, then on the old.
	got := w.sys.commands()
	restarts := 0
	for _, c := range got {
		if strings.HasPrefix(c, "restart ") {
			restarts++
		}
	}
	if restarts != 4 || !contains(got, "daemon-reload") {
		t.Fatalf("systemctl: %v", got)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestAnUpgradeThatCannotRestartRollsBack(t *testing.T) {
	w := newWorld(t)
	w.running = "1.1.0"
	w.sys.failRestart = install.ServeUnit
	st, err := Apply(context.Background(), w.options(upgrade.Request{}))
	// upgrade.Restarting fails for the old program too, so there is nothing to
	// say but where everything is.
	if err != nil || st.State != upgrade.Failed || !strings.Contains(st.Message, "rollback failed") || !strings.Contains(st.Message, w.l.Previous) {
		t.Fatalf("%+v %v", st, err)
	}
	if read(t, w.l.Binary) != string(program("1.0.0")) {
		t.Fatal("the old program is not back, though the restart is what failed")
	}
}

func TestAProgramThatIsNotTheReleaseChangesNothing(t *testing.T) {
	for name, tc := range map[string]func(w *world){
		"a wrong checksum": func(w *world) { w.m.sums["v1.1.0/magpie-linux-amd64"] = strings.Repeat("0", 64) },
		"the wrong version": func(w *world) {
			w.m.release("v1.1.0", map[string][]byte{"magpie-linux-amd64": program("9.9.9"), "magpie-linux-arm64": program("1.1.0")})
		},
		"no program for this system": func(w *world) {
			w.m.release("v1.1.0", map[string][]byte{"magpie-linux-arm64": program("1.1.0")})
		},
		"a program that does not run": func(w *world) {
			w.m.release("v1.1.0", map[string][]byte{"magpie-linux-amd64": []byte("#!/bin/sh\nexit 3\n"), "magpie-linux-arm64": program("1.1.0")})
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			tc(w)
			st, err := Apply(context.Background(), w.options(upgrade.Request{}))
			if err != nil || st.State != upgrade.Failed || !strings.Contains(st.Message, "nothing was changed") {
				t.Fatalf("%+v %v", st, err)
			}
			if read(t, w.l.Binary) != string(program("1.0.0")) || len(w.sys.commands()) != 0 || w.refresh != 0 {
				t.Fatal("something was changed")
			}
			if left, _ := filepath.Glob(filepath.Join(filepath.Dir(w.l.Binary), ".magpie-*.new.*")); len(left) > 0 {
				t.Fatalf("left over: %v", left)
			}
		})
	}
}

func TestOnlyANewerReleaseUnlessAskedFor(t *testing.T) {
	w := newWorld(t)
	w.m.latest = "v1.0.0"
	st, err := Apply(context.Background(), w.options(upgrade.Request{}))
	if err != nil || st.State != upgrade.Done || !strings.Contains(st.Message, "newest release is 1.0.0") || len(w.sys.commands()) != 0 {
		t.Fatalf("the newest is what runs: %+v %v", st, err)
	}
	// A version asked for is taken, older than the one that runs too.
	w.m.release("v0.9.0", map[string][]byte{"magpie-linux-amd64": program("0.9.0"), "magpie-linux-arm64": program("0.9.0")})
	w.running = "0.9.0"
	st, err = Apply(context.Background(), w.options(upgrade.Request{Version: "0.9.0"}))
	if err != nil || st.State != upgrade.Done || st.To != "0.9.0" || read(t, w.l.Binary) != string(program("0.9.0")) {
		t.Fatalf("going back: %+v %v", st, err)
	}
	st, _ = Apply(context.Background(), w.options(upgrade.Request{Version: "../../etc"}))
	if st.State != upgrade.Failed || !strings.Contains(st.Message, "not a release's version") {
		t.Fatalf("a path as the version: %+v", st)
	}
}


// A release whose SHA256SUMS carries a signature that does not verify is
// refused before anything is replaced; one without a signature goes on
// with a warning (the tests above).
func TestABadSignatureRefusesTheRelease(t *testing.T) {
	w := newWorld(t)
	w.m.sigs["v1.1.0"] = []byte("not a signature")
	st, err := Apply(context.Background(), w.options(upgrade.Request{}))
	if err != nil || st.State != upgrade.Failed || !strings.Contains(st.Message, "signature") || read(t, w.l.Binary) != string(program("1.0.0")) || len(w.sys.commands()) != 0 {
		t.Fatalf("%+v %v %v", st, err, w.sys.commands())
	}
}

// The database Magpie runs is dumped before the switch and restored, with
// magpie serve stopped, when the new program does not come up.
func TestARollbackRestoresTheDatabase(t *testing.T) {
	w := newWorld(t)
	w.running = "1.0.0" // the new program never comes up
	o := w.options(upgrade.Request{})
	o.Database = &Database{Container: "magpie-postgres", Name: "magpie"}
	st, err := Apply(context.Background(), o)
	if err != nil || st.State != upgrade.RolledBack {
		t.Fatalf("%+v %v", st, err)
	}
	got := strings.Join(w.sys.commands(), "|")
	for _, want := range []string{"docker exec magpie", "docker cp " + filepath.Join(w.l.BeforeDir(), "magpie.dump"), "stop " + install.ServeUnit,
		"docker cp magpie-postgres:/tmp/magpie-before.dump", "docker exec /tmp/magpie-before.dump"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %s", want, got)
		}
	}
	if read(t, w.l.Binary) != string(program("1.0.0")) {
		t.Fatal("the program was not put back")
	}
}

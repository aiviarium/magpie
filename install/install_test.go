package install

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/admin"
	"github.com/aiviarium/sparrow/go/adminiface"
	"github.com/aiviarium/sparrow/go/keyauth"
	"github.com/aiviarium/sparrow/go/node"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/internal/hubtest"
)

const hubLink = "sparrow://node?url=wss://hub.example.test/sparrow/ws&id=magpie&pin=AAAA"

// fakeSystem answers the commands of an install the way a machine that
// has Docker would, and records each with its standard input.
type fakeSystem struct {
	mu         sync.Mutex
	noDocker   bool
	account    bool
	containers map[string]bool // name -> running
	cmds       []string
	stdin      map[string][]byte
}

func newSystem() *fakeSystem {
	return &fakeSystem{containers: map[string]bool{}, stdin: map[string][]byte{}}
}

func (f *fakeSystem) Run(_ context.Context, in io.Reader, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := strings.Join(append([]string{name}, args...), " ")
	f.cmds = append(f.cmds, cmd)
	if in != nil {
		b, _ := io.ReadAll(in)
		f.stdin[cmd] = b
	}
	switch {
	case name == "id":
		if !f.account {
			return nil, errors.New("no such user")
		}
	case name == "useradd":
		f.account = true
	case name == "sh" && f.noDocker:
		return nil, errors.New("docker: not found")
	case name == "docker" && args[0] == "inspect":
		running, ok := f.containers[args[len(args)-1]]
		if !ok {
			return nil, errors.New("No such object")
		}
		return []byte(fmt.Sprint(running)), nil
	case name == "docker" && args[0] == "create":
		f.containers[args[2]] = false
	case name == "docker" && args[0] == "start":
		f.containers[args[1]] = true
	case name == "docker" && args[0] == "image":
		return nil, errors.New("No such image")
	case strings.HasSuffix(name, "/bun") && args[0] == "--version":
		if _, err := os.Stat(name); err != nil {
			return nil, err
		}
		return []byte(BunVersion + "\n"), nil
	}
	return nil, nil
}

func (f *fakeSystem) ran(prefix string) []string {
	var out []string
	for _, c := range f.cmds {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// bunZip is a release archive of a made-up Bun and the SHASUMS256.txt
// that lists it under every archive's name.
func bunZip(t *testing.T) (zipped, sums []byte) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("bun-linux-x64/bun")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("#!/bin/sh\necho a made-up bun\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	var s strings.Builder
	for _, n := range []string{"bun-linux-x64.zip", "bun-linux-x64-baseline.zip", "bun-linux-aarch64.zip"} {
		fmt.Fprintf(&s, "%s  %s\n", hex.EncodeToString(sum[:]), n)
	}
	return buf.Bytes(), []byte(s.String())
}

type env struct {
	t      *testing.T
	dir    string
	layout Layout
	sys    *fakeSystem
	hub    *hubtest.Hub
	out    strings.Builder
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "units"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, dir: dir, sys: newSystem(), hub: hubtest.New(t, ctx),
		layout: Layout{Etc: filepath.Join(dir, "etc"), Data: filepath.Join(dir, "var"), Binary: filepath.Join(dir, "bin", "magpie"),
			Lib: filepath.Join(dir, "lib"), UnitDir: filepath.Join(dir, "units")}}
}

func (e *env) file(name, content string) string {
	e.t.Helper()
	p := filepath.Join(e.dir, name)
	if err := os.WriteFile(p, []byte(content+"\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) options(a Answers) Options {
	zipped, sums := bunZip(e.t)
	if a.Hub == "" {
		a.Hub = hubLink
	}
	me := [2]int{os.Getuid(), os.Getgid()}
	return Options{root: &me, Answers: a, Out: &e.out, Version: "test", Executable: e.file("magpie-program", "a made-up program"), Layout: &e.layout, System: e.sys,
		IDs: func() (int, int, error) { return os.Getuid(), os.Getgid(), nil },
		Connect: func(ctx context.Context, n *node.Node) error {
			return e.hub.Connect(ctx, n, false)
		},
		Download: func(_ context.Context, url string) ([]byte, error) {
			if strings.HasSuffix(url, "SHASUMS256.txt") {
				return sums, nil
			}
			return zipped, nil
		},
		Linked: func(context.Context) (*Status, error) {
			return &Status{Linked: true, Slice: "magpie", Revision: 3, Version: "test"}, nil
		}}
}

func (e *env) install(a Answers) error {
	e.t.Helper()
	e.out.Reset()
	return Run(context.Background(), e.options(a))
}

func (e *env) key() *keyauth.Key {
	e.t.Helper()
	k, err := keyauth.LoadOrCreate(filepath.Join(e.layout.Secrets(), controllerFile))
	if err != nil {
		e.t.Fatal(err)
	}
	return k
}

func plan(t *testing.T, a Answers) string {
	t.Helper()
	var out strings.Builder
	if a.Hub == "" {
		a.Hub = hubLink
	}
	if err := Run(context.Background(), Options{Answers: a, Plan: true, Out: &out, Version: "test"}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestPlanSteps(t *testing.T) {
	full := plan(t, Answers{})
	for _, want := range []string{"account", "directories", "binary", "secrets", "docker", "postgres", "bun", "server config", "hub", "units", "linked", "127.0.0.1:5434"} {
		if !strings.Contains(full, want) {
			t.Errorf("the plan lacks %q:\n%s", want, full)
		}
	}
	dbFile := filepath.Join(t.TempDir(), "db-url")
	if err := os.WriteFile(dbFile, []byte("postgres://magpie:made-up@db.example.test/magpie\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	own := plan(t, Answers{DatabaseURLFile: dbFile, NoLiveDocuments: true})
	for _, not := range []string{"Docker from", "magpie-postgres", "SHASUMS256.txt"} {
		if strings.Contains(own, not) {
			t.Errorf("the plan has %q with a database of its own and no live documents:\n%s", not, own)
		}
	}
	if !strings.Contains(own, "the database of "+dbFile) {
		t.Errorf("the plan does not name the database:\n%s", own)
	}
}

func TestProblems(t *testing.T) {
	db := filepath.Join(t.TempDir(), "missing")
	for _, c := range []struct {
		a    Answers
		want []string
	}{
		{Answers{}, []string{"no hub to join", "--hub LINK"}},
		{Answers{Hub: "sparrow://node?url=wss://hub.example.test/ws&id=magpie"}, []string{"no pin="}},
		{Answers{Hub: hubLink, AdminGroups: []string{"admins"}, DatabaseURLFile: db, HubAdminTokenFile: db}, []string{`"admins" is not a group`, "--database-url-file", "--hub-admin-token-file"}},
	} {
		err := Run(context.Background(), Options{Answers: c.a, Plan: true})
		var p ProblemsError
		if !errors.As(err, &p) {
			t.Fatalf("%+v: err %v", c.a, err)
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%+v: the problems lack %q:\n%v", c.a, w, err)
			}
		}
	}
}

func TestIssuerGroups(t *testing.T) {
	a := Answers{IssuerID: "login.example.test"}
	a.Defaults()
	if len(a.AdminGroups) != 1 || a.AdminGroups[0] != hubtest.AdminGroup || a.MemberGroups[0] != hubtest.MemberGroup {
		t.Fatalf("groups: %v %v", a.AdminGroups, a.MemberGroups)
	}
}

// Without the slice, the install stops at the hub step with what the hub's
// administrator adds; with the administrator's credential it adds it; and
// installing again changes nothing.
func TestInstallJoin(t *testing.T) {
	e := newEnv(t)
	err := e.install(Answers{IssuerID: hubtest.Issuer})
	key := e.key()
	if err == nil || !strings.Contains(err.Error(), "the hub has no slice magpie for key "+key.Principal()) || !strings.Contains(err.Error(), "then run this again") {
		t.Fatalf("without a slice: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.layout.UnitDir, ServeUnit)); err == nil {
		t.Fatal("the unit was written before the hub had the slice")
	}

	token := e.file("hub-admin-token", hubtest.BootstrapToken)
	if err := e.install(Answers{IssuerID: hubtest.Issuer, HubAdminTokenFile: token}); err != nil {
		t.Fatalf("with the administrator's credential: %v\n%s", err, e.out.String())
	}
	snap, err := e.hub.Admin("").Get(e.hub.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s := snap.Config.Slices["magpie"]; s == nil || len(s.Scope) != 1 || s.Scope[0] != "magpie.*" {
		t.Fatalf("the hub's slices: %+v", snap.Config.Slices)
	}
	want := admin.Grant{Principal: key.Principal(), Target: adminiface.SliceFacetPrefix + "magpie", Level: admin.LevelManage}
	if len(snap.Config.Grants) != 1 || snap.Config.Grants[0] != want {
		t.Fatalf("the hub's grants: %+v", snap.Config.Grants)
	}
	rev := snap.Revision

	// What it wrote.
	c, err := config.ReadServer(e.layout.ServerFile())
	if err != nil {
		t.Fatal(err)
	}
	if c.Hub.Link != hubLink || c.Hub.KeyFile != filepath.Join(e.layout.Secrets(), controllerFile) || c.Documents.Bun != e.layout.Bun() ||
		c.Database.URLFile != filepath.Join(e.layout.Secrets(), DatabaseURLFile) || len(c.Access.Admins) != 1 || c.Access.Admins[0] != hubtest.AdminGroup {
		t.Fatalf("server.json: %+v", c)
	}
	unit, err := os.ReadFile(filepath.Join(e.layout.UnitDir, ServeUnit))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"User=magpie", "ExecStart=" + e.layout.Binary + " serve --config " + e.layout.ServerFile(), "After=network-online.target docker.service", "ReadWritePaths=" + e.layout.Data} {
		if !strings.Contains(string(unit), w) {
			t.Errorf("the unit lacks %q:\n%s", w, unit)
		}
	}
	for _, f := range []string{sealKeyFile, controllerFile, linkCredFile, DatabaseURLFile, postgresPass} {
		if fi, err := os.Stat(filepath.Join(e.layout.Secrets(), f)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("secret %s: %v %v", f, fi, err)
		}
	}
	if _, err := os.Stat(e.layout.Bun()); err != nil {
		t.Errorf("bun: %v", err)
	}

	// Postgres on loopback with its password in a file copied in, never in
	// the arguments of a command.
	creates := e.sys.ran("docker create")
	if len(creates) != 1 || !strings.Contains(creates[0], "-p 127.0.0.1:5434:5432") || !strings.Contains(creates[0], "POSTGRES_USER=magpie") || !strings.Contains(creates[0], PostgresImage) {
		t.Fatalf("docker create: %v", creates)
	}
	pw, _ := os.ReadFile(filepath.Join(e.layout.Secrets(), postgresPass))
	for _, cmd := range e.sys.cmds {
		if strings.Contains(cmd, strings.TrimSpace(string(pw))) {
			t.Errorf("the postgres password is on a command line: %s", cmd)
		}
	}
	if cp := e.sys.stdin["docker cp -a - "+PostgresName+":/run"]; !bytes.Contains(cp, bytes.TrimSpace(pw)) {
		t.Errorf("the password file was not copied in: %q", cp)
	}
	for _, w := range []string{"systemctl enable " + ServeUnit, "systemctl restart " + ServeUnit, "useradd"} {
		if len(e.sys.ran(w)) == 0 {
			t.Errorf("no %q in %v", w, e.sys.cmds)
		}
	}
	if !strings.Contains(e.out.String(), "dialed in, slice magpie revision 3") {
		t.Errorf("output:\n%s", e.out.String())
	}

	// Again: nothing changes.
	before := len(e.sys.cmds)
	if err := e.install(Answers{IssuerID: hubtest.Issuer, HubAdminTokenFile: token}); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.sys.cmds[before:] {
		for _, not := range []string{"docker create", "restart", "useradd", "daemon-reload", "apt-get"} {
			if strings.Contains(c, not) {
				t.Errorf("a second run ran %q", c)
			}
		}
	}
	if snap, err := e.hub.Admin("").Get(e.hub.Ctx); err != nil || snap.Revision != rev {
		t.Fatalf("a second run committed the hub's document again: %v %v", snap, err)
	}

	// install.sh put a new program in place first: the serve that runs
	// the old one is restarted.
	before = len(e.sys.cmds)
	o := e.options(Answers{IssuerID: hubtest.Issuer, HubAdminTokenFile: token})
	o.Linked = func(context.Context) (*Status, error) {
		return &Status{Linked: true, Slice: "magpie", Version: "0.0.9"}, nil
	}
	if err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(e.sys.cmds[before:], "systemctl restart "+ServeUnit) {
		t.Errorf("a serve of another version was not restarted: %v", e.sys.cmds[before:])
	}
	if !strings.Contains(e.out.String(), "up to date") || !strings.Contains(e.out.String(), "slice magpie is there") {
		t.Errorf("second run output:\n%s", e.out.String())
	}
}

// A hub whose administrator added the slice needs no credential, and a
// database of its own and no live documents leave Docker and Bun out.
func TestInstallOwnDatabase(t *testing.T) {
	e := newEnv(t)
	e.sys.noDocker = true
	e.hub.Slices(e.key().Principal(), "magpie")
	db := e.file("db-url", "postgres://magpie:made-up@db.example.test:5432/magpie")
	if err := e.install(Answers{DatabaseURLFile: db, NoLiveDocuments: true}); err != nil {
		t.Fatalf("%v\n%s", err, e.out.String())
	}
	for _, c := range e.sys.cmds {
		if strings.HasPrefix(c, "docker") || strings.Contains(c, "docker") || strings.HasSuffix(strings.Fields(c)[0], "/bun") {
			t.Errorf("ran %q", c)
		}
	}
	c, err := config.ReadServer(e.layout.ServerFile())
	if err != nil {
		t.Fatal(err)
	}
	if c.Database.URLFile != db || c.Documents.Bun != "" {
		t.Fatalf("server.json: %+v", c)
	}
	if unit, _ := os.ReadFile(filepath.Join(e.layout.UnitDir, ServeUnit)); strings.Contains(string(unit), "docker") {
		t.Errorf("the unit waits for Docker:\n%s", unit)
	}
	for _, f := range []string{postgresPass, DatabaseURLFile} {
		if _, err := os.Stat(filepath.Join(e.layout.Secrets(), f)); err == nil {
			t.Errorf("made %s without Postgres", f)
		}
	}
}

// Settings an administrator edited in server.json stay.
func TestInstallKeepsEdits(t *testing.T) {
	e := newEnv(t)
	e.hub.Slices(e.key().Principal(), "magpie")
	if err := e.install(Answers{NoLiveDocuments: true}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(e.layout.ServerFile())
	edited := strings.Replace(string(b), `"release": {`, `"release": {"url": "https://releases.example.test/magpie",`, 1)
	edited = strings.Replace(edited, `"repo": "aiviarium/magpie"`, `"repo": "acme/magpie"`, 1)
	if edited == string(b) {
		t.Fatalf("no release in server.json:\n%s", b)
	}
	if err := os.WriteFile(e.layout.ServerFile(), []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.install(Answers{NoLiveDocuments: true}); err != nil {
		t.Fatal(err)
	}
	c, err := config.ReadServer(e.layout.ServerFile())
	if err != nil {
		t.Fatal(err)
	}
	if c.Release.Repo != "acme/magpie" || c.Release.URL != "https://releases.example.test/magpie" {
		t.Fatalf("release: %+v", c.Release)
	}
}

func TestBunChecksum(t *testing.T) {
	zipped, sums := bunZip(t)
	if b, err := unzipBun(zipped, "bun-linux-x64.zip", sums); err != nil || !bytes.Contains(b, []byte("made-up bun")) {
		t.Fatalf("%q %v", b, err)
	}
	bad := bytes.Replace(sums, sums[:8], []byte("00000000"), 1)
	if _, err := unzipBun(zipped, "bun-linux-x64.zip", bad); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("a wrong checksum: %v", err)
	}
	if _, err := unzipBun(zipped, "bun-linux-riscv.zip", sums); err == nil || !strings.Contains(err.Error(), "lists no") {
		t.Fatalf("an unlisted archive: %v", err)
	}
}

// Joining a hub with --sign-in serves Magpie's own sign-in, makes the
// first invite and says what the hub's administrator adds to trust it.
func TestInstallJoinSignIn(t *testing.T) {
	e := newEnv(t)
	token := e.file("hub-admin-token", hubtest.BootstrapToken)
	o := e.options(Answers{HubAdminTokenFile: token, SignIn: true, Host: "id.example.test", Redirects: []string{"https://hub.example.test:7443/"}})
	o.Invite = func(context.Context) (string, time.Time, error) {
		return "https://id.example.test:8443/invite#made-up", time.Now().Add(time.Hour), nil
	}
	if err := Run(context.Background(), o); err != nil {
		t.Fatalf("%v\n%s", err, e.out.String())
	}
	c, err := config.ReadServer(e.layout.ServerFile())
	if err != nil {
		t.Fatal(err)
	}
	s := c.SignIn
	if !s.Enabled || s.Issuer != "https://id.example.test:8443" || s.IssuerID != "id.example.test" || s.Listen != ":8443" ||
		!slices.Equal(s.Redirects, []string{"https://hub.example.test:7443/"}) {
		t.Fatalf("signIn: %+v", s)
	}
	if !slices.Equal(c.Access.Admins, []string{"group:admin@id.example.test"}) || c.Hub.Link != hubLink {
		t.Fatalf("server.json: %+v", c)
	}
	for _, w := range []string{"issuer    https://id.example.test:8443", "id        id.example.test", "client    magpie-client", "CA file", "invite#made-up"} {
		if !strings.Contains(e.out.String(), w) {
			t.Errorf("the output lacks %q:\n%s", w, e.out.String())
		}
	}

	// Without a host it says what to pass.
	err = (&Installer{a: Answers{Hub: hubLink, SignIn: true}}).check()
	if err == nil || !strings.Contains(err.Error(), "--host") {
		t.Fatalf("no host: %v", err)
	}
}

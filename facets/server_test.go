package facets_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/api/apitest"
	"github.com/aiviarium/magpie/facets"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/release"
	"github.com/aiviarium/magpie/upgrade"
)

const (
	serverAdmin  = "user:ada@login.example.test"
	serverMember = "user:mo@login.example.test"
)

// newServerEnv serves magpie.server with a release source whose newest
// release, v0.2.0, has no release.json, and an upgrade channel in a
// directory of the test's.
func newServerEnv(t *testing.T) (*env, upgrade.Channel, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	mux := http.NewServeMux()
	mux.HandleFunc("/latest", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("v0.2.0")) })
	src := httptest.NewServer(mux)
	t.Cleanup(src.Close)
	root := t.TempDir()
	ch := upgrade.Channel{L: upgrade.Layout{Dir: filepath.Join(root, "upgrade"), RequestDir: filepath.Join(root, "request"), UnitDir: filepath.Join(root, "units")}}
	for _, d := range []string{ch.L.RequestDir, ch.L.UnitDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p := apitest.NewFake().Open()
	caller := func(_ context.Context, call *session.ServerCall) api.Actor {
		pr, _ := call.Principal()
		a := api.Actor{Principal: pr}
		if pr == serverAdmin {
			a.Groups = []string{"group:admin@login.example.test"}
		}
		return a
	}
	backupsDir := filepath.Join(root, "backups")
	fs, err := facets.Build(facets.Deps{Platform: p, Caller: caller, AdminGroups: []string{"group:admin@login.example.test"},
		Server: &facets.Server{Version: "0.1.0", Source: release.Source{URL: src.URL}, Upgrade: &ch, BackupsDir: backupsDir}})
	if err != nil {
		t.Fatal(err)
	}
	srv := node.New(node.Options{ID: "magpie"})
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
	return e, ch, backupsDir
}

// Everyone reads the server's status; administrators alone check, change
// and upgrade it. An upgrade needs the upgrade unit, and a release without
// a manifest to check needs force.
func TestServerFacet(t *testing.T) {
	e, ch, backupsDir := newServerEnv(t)
	st := e.ty("magpie.server")
	e.must(serverAdmin, "magpie.server", "Server.status", nil) // the first person seen
	info := e.fields("magpie.server", "ServerInfo", e.must(serverMember, "magpie.server", "Server.status", nil))
	if info["version"] != "0.1.0" || info["canUpgrade"] != false || info["autoUpgrade"] != false {
		t.Fatalf("status: %v", info)
	}
	for _, m := range []struct {
		method string
		in     any
	}{{"Server.checkRelease", nil}, {"Server.setAutoUpgrade", true}, {"Server.upgrade", st.MustStruct("UpgradeRequest", map[string]any{})},
		{"Server.backup", nil}, {"Server.backups", nil}, {"Server.restore", "magpie-backup-20260101T000000Z.tar.gz"}} {
		_, err := e.call(serverMember, "magpie.server", m.method, m.in)
		wantCode(t, "a member's "+m.method, err, status.PermissionDenied)
	}

	info = e.fields("magpie.server", "ServerInfo", e.must(serverAdmin, "magpie.server", "Server.checkRelease", nil))
	rel := e.fields("magpie.server", "ReleaseCheck", info["release"])
	if rel["latest"] != "0.2.0" || rel["newer"] != true || len(rel["blockers"].([]any)) != 1 {
		t.Fatalf("the check: %v", rel)
	}
	info = e.fields("magpie.server", "ServerInfo", e.must(serverAdmin, "magpie.server", "Server.setAutoUpgrade", true))
	if info["autoUpgrade"] != true {
		t.Fatalf("auto-upgrade: %v", info)
	}

	_, err := e.call(serverAdmin, "magpie.server", "Server.upgrade", st.MustStruct("UpgradeRequest", map[string]any{}))
	wantCode(t, "an upgrade without the unit", err, status.FailedPrecondition)
	if list := e.must(serverAdmin, "magpie.server", "Server.backups", nil); len(list.([]any)) != 0 {
		t.Fatalf("backups: %v", list)
	}
	if err := os.MkdirAll(backupsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	one := "magpie-backup-20260101T000000Z.tar.gz"
	if err := os.WriteFile(filepath.Join(backupsDir, one), []byte("a backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = e.call(serverAdmin, "magpie.server", "Server.restore", "")
	wantCode(t, "a restore without a name", err, status.InvalidArgument)
	_, err = e.call(serverAdmin, "magpie.server", "Server.restore", "../seal.key")
	wantCode(t, "a restore outside the backups folder", err, status.NotFound)
	_, err = e.call(serverAdmin, "magpie.server", "Server.restore", "magpie-backup-20990101T000000Z.tar.gz")
	wantCode(t, "a restore of one that is not there", err, status.NotFound)
	_, err = e.call(serverAdmin, "magpie.server", "Server.restore", one)
	wantCode(t, "a restore without the unit", err, status.FailedPrecondition)
	_, err = e.call(serverAdmin, "magpie.server", "Server.backup", nil)
	wantCode(t, "a backup without the unit", err, status.FailedPrecondition)
	if err := os.WriteFile(filepath.Join(ch.L.UnitDir, upgrade.UpgradePath), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = e.call(serverAdmin, "magpie.server", "Server.upgrade", st.MustStruct("UpgradeRequest", map[string]any{}))
	wantCode(t, "an upgrade past a blocker", err, status.FailedPrecondition)
	_, err = e.call(serverAdmin, "magpie.server", "Server.upgrade", st.MustStruct("UpgradeRequest", map[string]any{"version": "latest; reboot"}))
	wantCode(t, "a version that is not one", err, status.InvalidArgument)
	ref := e.fields("magpie.server", "JobRef", e.must(serverAdmin, "magpie.server", "Server.upgrade",
		st.MustStruct("UpgradeRequest", map[string]any{"force": true})))
	if ref["kind"] != facets.UpgradeKind {
		t.Fatalf("the job: %v", ref)
	}
	ref = e.fields("magpie.server", "JobRef", e.must(serverAdmin, "magpie.server", "Server.restore", one))
	if ref["kind"] != facets.RestoreKind {
		t.Fatalf("the restore's job: %v", ref)
	}
}

// The backups folder is listed newest first, and is administrators'.
func TestServerBackups(t *testing.T) {
	e, _, dir := newServerEnv(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	names := []string{"magpie-backup-20260101T000000Z.tar.gz", "magpie-backup-20260201T000000Z.tar.gz", "readme.txt"}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := e.must(serverAdmin, "magpie.server", "Server.backups", nil).([]any)
	if len(out) != 2 {
		t.Fatalf("the list: %v", out)
	}
	first := e.fields("magpie.server", "Backup", out[0])
	if first["name"] != names[1] || first["size"] != uint64(len(names[1])) {
		t.Fatalf("newest first: %v", first)
	}
}

// A backup goes out of the folder and back in as a byte stream; a bad,
// taken or short one leaves nothing.
func TestServerBackupTransfer(t *testing.T) {
	e, _, dir := newServerEnv(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	archive := []byte("a made-up backup archive, not a real tar")
	one := "magpie-backup-20260101T000000Z.tar.gz"
	if err := os.WriteFile(filepath.Join(dir, one), archive, 0o600); err != nil {
		t.Fatal(err)
	}
	st := e.ty("magpie.server")

	// Download streams the backup's record and its bytes.
	cc := e.open(serverAdmin, "magpie.server", "Server.downloadBackup", st.MustStruct("DownloadBackupInput", map[string]any{"name": one}))
	out, err := cc.Response(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	bd := e.fields("magpie.server", "BackupData", out)
	if rec := e.fields("magpie.server", "Backup", bd["backup"]); rec["name"] != one || rec["size"] != uint64(len(archive)) {
		t.Fatalf("the download's record: %v", rec)
	}
	var got bytes.Buffer
	if _, err := io.Copy(&got, readCtx{e.ctx, cc.Reader(uint64(bd["data"].(value.Token)))}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), archive) {
		t.Fatalf("downloaded %q", got.Bytes())
	}
	_, err = e.call(serverAdmin, "magpie.server", "Server.downloadBackup", st.MustStruct("DownloadBackupInput", map[string]any{"name": "../seal.key"}))
	wantCode(t, "a download outside the backups folder", err, status.NotFound)

	// Upload reads a byte stream into a new backup.
	put := func(name string, data []byte, size int) (any, error) {
		in := st.MustStruct("BackupPut", map[string]any{"name": name, "size": uint64(size), "data": value.Token(1)})
		cc := e.open(serverAdmin, "magpie.server", "Server.uploadBackup", in)
		w := cc.Writer(e.ctx, 1)
		go func() {
			_, _ = w.Write(data)
			_ = w.Close()
		}()
		return cc.Response(e.ctx)
	}
	two := "magpie-backup-20260201T000000Z.tar.gz"
	out, err = put(two, archive, len(archive))
	if err != nil {
		t.Fatal(err)
	}
	if rec := e.fields("magpie.server", "Backup", out); rec["name"] != two || rec["size"] != uint64(len(archive)) {
		t.Fatalf("the upload's answer: %v", rec)
	}
	if b, err := os.ReadFile(filepath.Join(dir, two)); err != nil || !bytes.Equal(b, archive) {
		t.Fatalf("the uploaded backup: %q %v", b, err)
	}

	// A name that is not a backup's, or is taken, is refused before any bytes.
	_, err = e.call(serverAdmin, "magpie.server", "Server.uploadBackup", st.MustStruct("BackupPut", map[string]any{"name": "../seal.key", "size": uint64(1), "data": value.Token(1)}))
	wantCode(t, "an upload outside the backups folder", err, status.InvalidArgument)
	_, err = e.call(serverAdmin, "magpie.server", "Server.uploadBackup", st.MustStruct("BackupPut", map[string]any{"name": one, "size": uint64(1), "data": value.Token(1)}))
	wantCode(t, "an upload of one that is there", err, status.AlreadyExists)

	// A short upload leaves neither the backup nor its part.
	short := "magpie-backup-20260301T000000Z.tar.gz"
	_, err = put(short, archive[:4], len(archive))
	wantCode(t, "a short upload", err, status.InvalidArgument)
	for _, name := range []string{short, short + ".part"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s is left: %v", name, err)
		}
	}
}

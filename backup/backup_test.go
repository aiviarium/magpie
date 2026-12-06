package backup_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiviarium/magpie/backup"
	"github.com/aiviarium/magpie/backups"
	"github.com/aiviarium/magpie/blobs"
	"github.com/aiviarium/magpie/config"
)

// at is the time of the backups the tests make.
var at = time.Date(2026, 12, 6, 10, 11, 12, 0, time.UTC)

// fakeStore is a running install's blob records and files, and the store's
// schema and data, without a database.
type fakeStore struct {
	list     []blobs.Blob
	files    map[string][]byte // by SHA-256 in hex
	restored map[string][]byte
	has      bool
	schema   int
}

func (s *fakeStore) List(context.Context) ([]blobs.Blob, error) { return s.list, nil }

func (s *fakeStore) Open(b blobs.Blob, offset, length uint64) (io.ReadCloser, uint64, error) {
	data := s.files[hex.EncodeToString(b.SHA256)]
	return io.NopCloser(bytes.NewReader(data)), uint64(len(data)), nil
}

func (s *fakeStore) Restore(sum []byte, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if !bytes.Equal(b, s.files[hex.EncodeToString(sum)]) {
		return errors.New("the blob does not match")
	}
	if s.restored == nil {
		s.restored = map[string][]byte{}
	}
	s.restored[hex.EncodeToString(sum)] = b
	return nil
}

func (s *fakeStore) HasData(context.Context) (bool, error) { return s.has, nil }
func (s *fakeStore) Schema(context.Context) (int, error)   { return s.schema, nil }

// fakeSystem stands in for Docker and systemctl: it keeps the files of the
// container, and records the commands.
type fakeSystem struct {
	cmds     []string
	files    map[string][]byte // in the container, by path
	dump     []byte            // what pg_dump writes
	restored []byte            // what pg_restore read
	active   bool
}

func (f *fakeSystem) Run(ctx context.Context, in io.Reader, name string, args ...string) ([]byte, error) {
	f.cmds = append(f.cmds, strings.Join(append([]string{name}, args...), " "))
	switch {
	case name == "docker" && args[0] == "exec" && has(args, "pg_dump"):
		f.files[after(args, "-f")] = f.dump
	case name == "docker" && args[0] == "exec" && has(args, "pg_restore"):
		f.restored = f.files[args[len(args)-1]]
	case name == "docker" && args[0] == "cp":
		from, to := args[1], args[2]
		if _, p, ok := strings.Cut(from, ":"); ok {
			return nil, os.WriteFile(to, f.files[p], 0o600)
		}
		_, p, _ := strings.Cut(to, ":")
		b, err := os.ReadFile(from)
		if err != nil {
			return nil, err
		}
		f.files[p] = b
	case name == "systemctl" && args[0] == "start":
		f.active = true
	case name == "systemctl" && args[0] == "stop":
		f.active = false
	}
	return nil, nil
}

func has(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func after(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func (f *fakeSystem) commands() string { return strings.Join(f.cmds, "|") }

// install is a server.json in dir, with its secrets and a blob store.
func install(t *testing.T, dir string) (*config.Server, *fakeStore, *fakeSystem) {
	t.Helper()
	secrets := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(secrets, "seal.key")
	if err := os.WriteFile(key, []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	url := filepath.Join(secrets, "database-url")
	if err := os.WriteFile(url, []byte("postgres://magpie:pw@127.0.0.1:5432/magpie"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &config.Server{DataDir: dir, SecretKeyFile: key, Database: config.Database{URLFile: url}}
	content := []byte("the bytes of a blob")
	sum := sha256.Sum256(content)
	st := &fakeStore{schema: 3, files: map[string][]byte{hex.EncodeToString(sum[:]): content},
		list: []blobs.Blob{{ID: [16]byte{1}, Name: "a.txt", Size: uint64(len(content)), SHA256: sum[:]}}}
	return c, st, &fakeSystem{files: map[string][]byte{}, dump: []byte("a database dump")}
}

func read(t *testing.T, path string) map[string][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string][]byte{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = b
	}
}

func TestCreateAndRestore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c, st, sys := install(t, filepath.Join(dir, "one"))
	out := filepath.Join(dir, "one", "backups", "made.tar.gz")
	info, err := backup.Create(ctx, backup.Options{Config: c, Store: st, Version: "v0.2.0", System: sys, Now: func() time.Time { return at }}, out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Name != "made.tar.gz" || info.Size == 0 || !info.CreatedAt.Equal(at) {
		t.Fatalf("%+v", info)
	}
	if fi, err := os.Stat(out); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the archive: %v %v", fi, err)
	}

	files := read(t, out)
	var m backup.Manifest
	if err := json.Unmarshal(files[backup.ManifestName], &m); err != nil {
		t.Fatal(err)
	}
	if m.Format != backup.Format || m.MagpieVersion != "0.2.0" || m.SchemaVersion != 3 || !m.CreatedAt.Equal(at) ||
		m.Database != backup.DatabasePostgres || m.Blobs != backup.BlobsFilesystem {
		t.Fatalf("the manifest: %+v", m)
	}
	if string(files[backup.DatabaseName]) != "a database dump" {
		t.Fatalf("the database: %q", files[backup.DatabaseName])
	}
	content := []byte("the bytes of a blob")
	sum := sha256.Sum256(content)
	if !bytes.Equal(files[backup.BlobsDir+hex.EncodeToString(sum[:])], content) {
		t.Fatalf("the blobs: %v", files)
	}
	if !bytes.Equal(files[backup.SealKeyName], []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n")) {
		t.Fatalf("the sealing key: %q", files[backup.SealKeyName])
	}

	// Onto a fresh install.
	c2, st2, sys2 := install(t, filepath.Join(dir, "two"))
	st2.list, st2.files = st.list, st.files
	healthy := false
	err = backup.Restore(ctx, backup.Options{Config: c2, Store: st2, Version: "0.2.0", System: sys2,
		Healthy: func(context.Context) error { healthy = true; return nil }}, out, false)
	if err != nil {
		t.Fatal(err)
	}
	if !healthy {
		t.Fatal("the restore did not wait for the server")
	}
	if !bytes.Equal(st2.restored[hex.EncodeToString(sum[:])], content) {
		t.Fatalf("the blobs put back: %v", st2.restored)
	}
	if b, err := os.ReadFile(c2.SecretKeyFile); err != nil || !bytes.Equal(b, files[backup.SealKeyName]) {
		t.Fatalf("the sealing key: %q %v", b, err)
	}
	if fi, err := os.Stat(c2.SecretKeyFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the sealing key's mode: %v %v", fi, err)
	}
	if string(sys2.restored) != "a database dump" {
		t.Fatalf("the database put back: %q", sys2.restored)
	}
	got := sys2.commands()
	for _, want := range []string{"systemctl stop magpie-serve.service", "systemctl start magpie-serve.service", "docker exec magpie-postgres pg_restore"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %s", want, got)
		}
	}
}

func TestRestoreRefusals(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c, st, sys := install(t, filepath.Join(dir, "one"))
	out := filepath.Join(dir, "one", "backups", "made.tar.gz")
	if _, err := backup.Create(ctx, backup.Options{Config: c, Store: st, Version: "0.2.0", System: sys, Now: func() time.Time { return at }}, out); err != nil {
		t.Fatal(err)
	}
	opts := func() backup.Options {
		c2, st2, sys2 := install(t, filepath.Join(dir, "two"))
		st2.list, st2.files = st.list, st.files
		return backup.Options{Config: c2, Store: st2, Version: "0.2.0", System: sys2,
			Healthy: func(context.Context) error { return nil }}
	}

	o := opts()
	o.Store.(*fakeStore).has = true
	if err := backup.Restore(ctx, o, out, false); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("restoring over data: %v", err)
	}
	if o.System.(*fakeSystem).commands() != "" {
		t.Fatalf("it changed something before refusing: %s", o.System.(*fakeSystem).commands())
	}
	if err := backup.Restore(ctx, o, out, true); err != nil {
		t.Fatalf("restoring over data with force: %v", err)
	}

	o = opts()
	o.Store.(*fakeStore).schema = 2
	if err := backup.Restore(ctx, o, out, false); err == nil || !strings.Contains(err.Error(), "newer magpie") {
		t.Fatalf("a newer schema: %v", err)
	}

	// A format this magpie does not read.
	bad := filepath.Join(dir, "bad.tar.gz")
	b, _ := json.Marshal(backup.Manifest{Format: 2})
	writeArchive(t, bad, entry{backup.ManifestName, b})
	if err := backup.Restore(ctx, opts(), bad, false); err == nil || !strings.Contains(err.Error(), "format 2") {
		t.Fatalf("a format from later: %v", err)
	}
}

// entry is one file of an archive the tests write by hand.
type entry struct {
	name string
	data []byte
}

func writeArchive(t *testing.T, path string, entries ...entry) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o600, Size: int64(len(e.data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// A restore reads the whole archive before it stops the server: one cut
// short, one with a blob that is not what its name says, or one without a
// database or a sealing key, changes nothing.
func TestRestoreRefusesAnUnverifiedArchive(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c, st, sys := install(t, filepath.Join(dir, "one"))
	out := filepath.Join(dir, "one", "backups", "made.tar.gz")
	if _, err := backup.Create(ctx, backup.Options{Config: c, Store: st, Version: "0.2.0", System: sys, Now: func() time.Time { return at }}, out); err != nil {
		t.Fatal(err)
	}
	opts := func() backup.Options {
		c2, st2, sys2 := install(t, filepath.Join(dir, "two"))
		st2.list, st2.files = st.list, st.files
		return backup.Options{Config: c2, Store: st2, Version: "0.2.0", System: sys2, Healthy: func(context.Context) error { return nil }}
	}

	whole, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(dir, "cut.tar.gz")
	if err := os.WriteFile(cut, whole[:len(whole)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	o := opts()
	if err := backup.Restore(ctx, o, cut, true); err == nil {
		t.Fatal("an archive cut short was taken")
	}
	if got := o.System.(*fakeSystem).commands(); got != "" {
		t.Fatalf("an archive cut short changed something: %s", got)
	}

	good := []byte("good")
	sum := sha256.Sum256(good)
	m, _ := json.Marshal(backup.Manifest{Format: backup.Format, SchemaVersion: 3, Database: backup.DatabasePostgres, Blobs: backup.BlobsFilesystem})
	bad := filepath.Join(dir, "bad.tar.gz")
	writeArchive(t, bad,
		entry{backup.ManifestName, m},
		entry{backup.DatabaseName, []byte("a dump")},
		entry{backup.BlobsDir + hex.EncodeToString(sum[:]), []byte("not good")},
		entry{backup.SealKeyName, []byte("a key")})
	o = opts()
	if err := backup.Restore(ctx, o, bad, true); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("a blob that is not its name's: %v", err)
	}
	if got := o.System.(*fakeSystem).commands(); got != "" {
		t.Fatalf("a blob that is not its name's changed something: %s", got)
	}

	for _, missing := range []string{backup.DatabaseName, backup.SealKeyName} {
		var entries []entry
		for _, e := range []entry{{backup.ManifestName, m}, {backup.DatabaseName, []byte("a dump")}, {backup.SealKeyName, []byte("a key")}} {
			if e.name != missing {
				entries = append(entries, e)
			}
		}
		p := filepath.Join(dir, strings.ReplaceAll(missing, "/", "-")+".tar.gz")
		writeArchive(t, p, entries...)
		o = opts()
		if err := backup.Restore(ctx, o, p, true); err == nil || !strings.Contains(err.Error(), "holds no") {
			t.Fatalf("without %s: %v", missing, err)
		}
		if got := o.System.(*fakeSystem).commands(); got != "" {
			t.Fatalf("without %s it changed something: %s", missing, got)
		}
	}
}

func TestList(t *testing.T) {
	dir := t.TempDir()
	names := []string{
		"magpie-backup-20260101T000000Z.tar.gz",
		"magpie-backup-20260301T000000Z.tar.gz",
		"magpie-backup-20260201T000000Z.tar.gz",
		"notes.txt",
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list, err := backups.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range list {
		got = append(got, b.Name)
	}
	want := "magpie-backup-20260301T000000Z.tar.gz,magpie-backup-20260201T000000Z.tar.gz,magpie-backup-20260101T000000Z.tar.gz"
	if strings.Join(got, ",") != want {
		t.Fatalf("newest first: %v", got)
	}
	if list, err := backups.List(filepath.Join(dir, "none")); err != nil || len(list) != 0 {
		t.Fatalf("a folder that is not there: %v %v", list, err)
	}
}

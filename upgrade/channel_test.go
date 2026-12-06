package upgrade

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestTheRequestChannel(t *testing.T) {
	root := t.TempDir()
	l := Layout{Dir: filepath.Join(root, "upgrade"), RequestDir: filepath.Join(root, "upgrade", "request"), UnitDir: filepath.Join(root, "units")}
	if err := os.MkdirAll(l.UnitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(l.RequestDir, 0o750); err != nil {
		t.Fatal(err)
	}
	c := Channel{L: l}
	if s, err := c.State(); s != nil || err != nil {
		t.Fatalf("before any upgrade: %v %v", s, err)
	}
	if c.Installed() {
		t.Fatal("no upgrade unit is there")
	}
	if err := os.WriteFile(filepath.Join(l.UnitDir, UpgradePath), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !c.Installed() {
		t.Fatal("the upgrade unit is there")
	}
	if err := c.Ask(Request{ID: "r1", Version: "v1.1.0", Job: "j", By: "user:ada"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Ask(Request{ID: "r2"}); !errors.Is(err, ErrAsked) {
		t.Fatalf("a second request: %v", err)
	}
	if err := c.Ask(Request{ID: "r3", Version: "latest; rm -rf /"}); err == nil {
		t.Fatal("a version that is not one")
	}
	r, err := readRequest(l)
	if err != nil || r.ID != "r1" || r.Version != "v1.1.0" || r.By != "user:ada" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := os.Stat(l.requestFile()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the request stays, so the unit would start again")
	}
	// The directory is the magpie account's: a link in it is not followed,
	// and a version that is not one is refused.
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte(`{"id":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, l.requestFile()); err != nil {
		t.Fatal(err)
	}
	if _, err := readRequest(l); err == nil {
		t.Fatal("a link was followed")
	}
	if _, err := os.Lstat(l.requestFile()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a request that is refused stays, so the unit would start again")
	}
	if err := os.WriteFile(l.requestFile(), []byte(`{"id":"x","version":"$(reboot)"}`), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := readRequest(l); err == nil {
		t.Fatal("a version that is not one was taken")
	}
}

// A request says what to do: an old one without an action is an upgrade,
// and a backup or restore carries only what its action takes.
func TestBackupRequests(t *testing.T) {
	root := t.TempDir()
	l := Layout{Dir: filepath.Join(root, "upgrade"), RequestDir: filepath.Join(root, "request")}
	if err := os.MkdirAll(l.RequestDir, 0o750); err != nil {
		t.Fatal(err)
	}
	c := Channel{L: l}
	if err := c.Ask(Request{ID: "b1", Action: ActionBackup}); err != nil {
		t.Fatal(err)
	}
	r, err := readRequest(l)
	if err != nil || r.What() != ActionBackup {
		t.Fatalf("%+v %v", r, err)
	}
	for _, bad := range []Request{
		{ID: "b2", Action: ActionBackup, Version: "v1.0.0"},
		{ID: "b3", Action: ActionBackup, Force: true},
		{ID: "r1", Action: ActionRestore, Backup: "../seal.key"},
		{ID: "r2", Action: ActionRestore},
		{ID: "x", Action: "reboot"},
	} {
		if err := c.Ask(bad); err == nil {
			t.Errorf("took %+v", bad)
		}
	}
	if err := c.Ask(Request{ID: "r3", Action: ActionRestore, Backup: "magpie-backup-20260101T000000Z.tar.gz", Force: true}); err != nil {
		t.Fatal(err)
	}
	r, err = readRequest(l)
	if err != nil || r.What() != ActionRestore || r.Backup != "magpie-backup-20260101T000000Z.tar.gz" || !r.Force {
		t.Fatalf("%+v %v", r, err)
	}
}

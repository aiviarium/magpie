package seal

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSealOpen(t *testing.T) {
	k, err := ParseKey(Generate())
	if err != nil {
		t.Fatal(err)
	}
	s := k.Seal([]byte("hunter2"), "secrets/hub/a")
	if bytes.Contains(s, []byte("hunter2")) {
		t.Fatal("the sealed value holds the plain text")
	}
	v, err := k.Open(s, "secrets/hub/a")
	if err != nil || string(v) != "hunter2" {
		t.Fatalf("open: %q %v", v, err)
	}
	if _, err := k.Open(s, "secrets/hub/b"); !errors.Is(err, ErrOpen) {
		t.Fatalf("another context opens: %v", err)
	}
	other, _ := ParseKey(Generate())
	if _, err := other.Open(s, "secrets/hub/a"); !errors.Is(err, ErrOpen) {
		t.Fatalf("another key opens: %v", err)
	}
	s[len(s)-1] ^= 1
	if _, err := k.Open(s, "secrets/hub/a"); !errors.Is(err, ErrOpen) {
		t.Fatalf("a damaged value opens: %v", err)
	}
}

func TestLoadKeyRefusesOpenModes(t *testing.T) {
	p := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(p, []byte(Generate()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKey(p); err == nil {
		t.Fatal("a key readable by others loads")
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKey(p); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseKey("abcd"); err == nil {
		t.Fatal("a short key parses")
	}
}

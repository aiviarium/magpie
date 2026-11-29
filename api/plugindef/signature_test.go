package plugindef_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/aiviarium/rookery/platform/api/plugindef"
)

func TestSignatures(t *testing.T) {
	files := map[string][]byte{"plugin.json": []byte(`{"id":"x"}`), "plugin.ts": []byte("export default 1\n"), "scripts/x.sh": []byte("echo\n")}
	d := plugindef.Digest(files["plugin.json"], []byte{1, 2}, files)
	priv, pub, err := plugindef.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := plugindef.ParsePrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := plugindef.Signer(files, d); !errors.Is(err, plugindef.ErrUnsigned) {
		t.Fatalf("unsigned: %v", err)
	}
	files[plugindef.SignatureFile] = plugindef.Sign(key, d)
	if !bytes.Equal(plugindef.Digest(files["plugin.json"], []byte{1, 2}, files), d) {
		t.Fatal("the digest covers plugin.sig")
	}
	if s, err := plugindef.Signer(files, d); err != nil || s != pub {
		t.Fatalf("signed: %q %v, want %s", s, err, pub)
	}

	// A file, the definition or a file's name changing changes the digest.
	for name, other := range map[string][]byte{
		"a file":         plugindef.Digest(files["plugin.json"], []byte{1, 2}, with(files, "scripts/x.sh", "echo hi\n")),
		"the definition": plugindef.Digest(files["plugin.json"], []byte{1, 3}, files),
		"a new file":     plugindef.Digest(files["plugin.json"], []byte{1, 2}, with(files, "tasks/y.yml", "")),
	} {
		if _, err := plugindef.Signer(files, other); err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("%s changed: %v", name, err)
		}
	}

	// Trust: none trusts anything; otherwise only a good signature by a
	// key in the list.
	_, pub2, _ := plugindef.NewKey()
	if s, why := plugindef.Trusted(nil, files, d); s != pub || why != "" {
		t.Fatalf("no keys: %q %q", s, why)
	}
	if _, why := plugindef.Trusted([]string{pub2, pub}, files, d); why != "" {
		t.Fatalf("a trusted key: %q", why)
	}
	if _, why := plugindef.Trusted([]string{pub2}, files, d); !strings.Contains(why, "is not one") {
		t.Fatalf("another key: %q", why)
	}
	delete(files, plugindef.SignatureFile)
	if _, why := plugindef.Trusted([]string{pub}, files, d); !strings.Contains(why, "not signed") {
		t.Fatalf("unsigned: %q", why)
	}
}

func TestKeys(t *testing.T) {
	_, pub, _ := plugindef.NewKey()
	if k, err := plugindef.ParseKey(pub); err != nil || plugindef.KeyText(k) != pub {
		t.Fatalf("%s: %v", pub, err)
	}
	for _, bad := range []string{"", "ed25519:", "ed25519:AAAA", strings.TrimPrefix(pub, "ed25519:"), "rsa:" + pub[8:]} {
		if _, err := plugindef.ParseKey(bad); err == nil {
			t.Fatalf("%q parsed", bad)
		}
	}
	if _, err := plugindef.ParsePrivateKey([]byte(pub)); err == nil {
		t.Fatal("a public key read as a private one")
	}
}

func TestReadFiles(t *testing.T) {
	fsys := fstest.MapFS{
		"p/plugin.json":          {Data: []byte("{}")},
		"p/scripts/a.sh":         {Data: []byte("a")},
		"p/node_modules/x/x.js":  {Data: []byte("x")},
		"p/.git/HEAD":            {Data: []byte("h")},
		"p/target/debug/out.bin": {Data: []byte("o")},
	}
	got, err := plugindef.ReadFiles(fsys, "p")
	if err != nil || len(got) != 2 || string(got["scripts/a.sh"]) != "a" || got["plugin.json"] == nil {
		t.Fatalf("%v %v", got, err)
	}
}

func with(files map[string][]byte, name, data string) map[string][]byte {
	out := map[string][]byte{}
	for k, v := range files {
		out[k] = v
	}
	out[name] = []byte(data)
	return out
}

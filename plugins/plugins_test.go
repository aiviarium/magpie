package plugins_test

import (
	"context"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/web"
	"github.com/aiviarium/sparrow/go/websign"

	"github.com/aiviarium/rookery/platform/plugins"
	"github.com/aiviarium/rookery/platform/seal"
)

func newKey(t *testing.T) *seal.Key {
	k, err := seal.ParseKey(seal.Generate())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// A client half signed by the plugin's key, certified for its namespace
// by the root, verifies with the root alone; another namespace does not.
func TestSignerCertifiesThePluginsNamespace(t *testing.T) {
	ctx := context.Background()
	st, key := plugins.NewMemoryStore(), newKey(t)
	s, err := plugins.NewSigner(ctx, st, key)
	if err != nil {
		t.Fatal(err)
	}
	mod, err := s.Sign(ctx, "fixture", "1.2.0", []byte("export default 1"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := web.DecodeEntry(mod.Entry)
	if err != nil {
		t.Fatal(err)
	}
	ext, err := s.WebExtension(ctx, []string{"fixture"})
	if err != nil {
		t.Fatal(err)
	}
	anns, err := web.ParseTopLevel(ext, [][]byte{s.RootPublic()})
	if err != nil {
		t.Fatal(err)
	}
	d := cbor.NewDecoder(anns[web.AnnKeys])
	if n, _ := d.ArrayHead(); n != 1 {
		t.Fatal("one certificate")
	}
	raw, _ := d.Raw()
	cert, err := websign.DecodeCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	v := &websign.Verifier{Roots: [][]byte{s.RootPublic()}, Certificates: []*websign.Certificate{cert}, Now: time.Now().Unix()}
	if r := v.Verify(e.Module); r != websign.ReasonOK {
		t.Fatalf("verify: %s", r)
	}
	if !e.Module.VerifyFile([]byte("export default 1")) {
		t.Fatal("the file's hash")
	}
	// The same keys after a restart.
	s2, err := plugins.NewSigner(ctx, st, key)
	if err != nil {
		t.Fatal(err)
	}
	if string(s2.RootPublic()) != string(s.RootPublic()) {
		t.Fatal("a new root key after a restart")
	}
	// A module of another plugin signed with fixture's key is refused.
	other, _ := s.Sign(ctx, "other", "1.0.0", []byte("x"))
	oe, _ := web.DecodeEntry(other.Entry)
	if r := v.Verify(oe.Module); r == websign.ReasonOK {
		t.Fatal("other's module verified with only fixture's certificate")
	}
}

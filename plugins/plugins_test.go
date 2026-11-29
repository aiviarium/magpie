package plugins_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/web"
	"github.com/aiviarium/sparrow/go/websign"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/pgtest"
	"github.com/aiviarium/rookery/platform/plugins"
	"github.com/aiviarium/rookery/platform/seal"
)

func TestManifest(t *testing.T) {
	m, err := plugins.ReadManifest("testdata/fixture")
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "fixture" || m.Host != "host.ts" || len(m.HostJobs()) != 1 {
		t.Fatalf("%+v", m)
	}
	if w, ok := m.Webhook("push"); !ok || w.Job != "fixture.double" {
		t.Fatalf("webhook %v %v", w, ok)
	}
	for _, bad := range []string{
		`{"id":"Bad","version":"1.0.0"}`,
		`{"id":"rookery","version":"1.0.0"}`,
		`{"id":"x","version":"one"}`,
		`{"id":"x","version":"1.0.0","host":"../evil.ts"}`,
		`{"id":"x","version":"1.0.0","contributes":{"jobs":[{"id":"y.build"}]}}`,
		`{"id":"x","version":"1.0.0","contributes":{"webhooks":[{"id":"x.h","job":"x.none"}]}}`,
	} {
		if _, err := plugins.ParseManifest([]byte(bad)); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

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

func TestPGStore(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	st := &plugins.PGStore{Pool: pool}
	if err := st.Put(ctx, plugins.Record{ID: "fixture", Dir: "/p", Manifest: []byte(`{"id":"fixture"}`), Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetProblem(ctx, "fixture", "broke"); err != nil {
		t.Fatal(err)
	}
	r, err := st.Get(ctx, "fixture")
	if err != nil || r.Problem != "broke" || !r.Enabled || r.Dir != "/p" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := st.Get(ctx, "none"); !errors.Is(err, api.ErrNotFound) {
		t.Fatal(err)
	}
	a, err := st.AddKey(ctx, "root", []byte("one"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := st.AddKey(ctx, "root", []byte("two"))
	if string(a) != "one" || string(b) != "one" {
		t.Fatalf("keys %q %q", a, b)
	}
	if err := st.Delete(ctx, "fixture"); err != nil {
		t.Fatal(err)
	}
	if rs, _ := st.List(ctx); len(rs) != 0 {
		t.Fatal(rs)
	}
}

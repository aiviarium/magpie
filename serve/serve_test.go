package serve_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/adminiface"
	"github.com/aiviarium/sparrow/go/keyauth"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/transport/pipe"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/internal/hubtest"
	"github.com/aiviarium/magpie/pgtest"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/serve"
	"github.com/aiviarium/magpie/slicectl"
)

// magpie serve against a hub in memory and a database of its own: it
// links through its slice, a member calls magpie.spaces over the hub, the
// local socket reports the link, and a restart keeps the link credential.
func TestServe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	h := hubtest.New(t, ctx)
	dir := t.TempDir()
	secrets := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, v string) string {
		p := filepath.Join(secrets, name)
		if err := os.WriteFile(p, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	c := &config.Server{DataDir: dir, SecretKeyFile: write("seal.key", seal.Generate()),
		Database: config.Database{URLFile: write("database-url", pgtest.URL(t))},
		Hub:      config.Hub{Link: "sparrow://node?url=wss://hub.example.test/sparrow/ws&id=magpie", KeyFile: filepath.Join(secrets, "controller.key")},
		Access:   config.Access{Admins: []string{hubtest.AdminGroup}, Members: []string{hubtest.MemberGroup}}}
	path := filepath.Join(dir, "server.json")
	writeJSON(t, path, c)
	c, err := config.ReadServer(path)
	if err != nil {
		t.Fatal(err)
	}
	key, err := keyauth.LoadOrCreate(c.Hub.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	h.Slices(key.Principal(), "magpie", "acme")
	socket := filepath.Join(dir, "local.sock")

	start := func() (stop func()) {
		ready := make(chan struct{})
		rctx, rcancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- serve.Run(rctx, serve.Options{Config: c, Version: "1.2.3-test", SocketPath: socket, Connect: h.Connect,
				Hub:   slicectl.Options{ConfirmWithin: 3 * time.Second, Timeout: 3 * time.Second, Retry: 20 * time.Millisecond},
				Ready: func(*serve.Server) { close(ready) }})
		}()
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("magpie serve ended: %v", err)
		case <-ctx.Done():
			t.Fatal("magpie serve did not link")
		}
		return func() {
			rcancel()
			if err := <-done; err != nil {
				t.Errorf("magpie serve: %v", err)
			}
		}
	}
	stop := start()

	mo := h.Client(hubtest.MemberToken)
	if _, err := mo.Call(ctx, "magpie.spaces", "Spaces.list", nil); err != nil {
		t.Fatalf("a member lists spaces: %v", err)
	}

	local := func() map[string]any {
		t.Helper()
		conn, err := pipe.DialUnix(ctx, socket, nil)
		if err != nil {
			t.Fatal(err)
		}
		n := node.New(node.Options{})
		if err := n.Connect(ctx, conn, false); err != nil {
			t.Fatal(err)
		}
		defer n.Close()
		out, err := n.Call(ctx, "magpie.local", "Local.status", nil)
		if err != nil {
			t.Fatal(err)
		}
		m, err := sval.New(n.Session().PeerFacet("magpie.local")).Fields("LocalStatus", out)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	st := local()
	if st["linked"] != true || st["slice"] != "magpie" || st["controller"] != key.Principal() || st["version"] != "1.2.3-test" ||
		st["migration"] == uint64(0) || st["problem"] != nil {
		t.Fatalf("the local status: %v", st)
	}
	cred, err := os.ReadFile(c.Hub.LinkCredentialFile)
	if err != nil {
		t.Fatal(err)
	}
	sc := h.Admin(adminiface.SliceFacetPrefix + "magpie")
	before, err := sc.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	stop()
	stop = start()
	defer stop()
	again, _ := os.ReadFile(c.Hub.LinkCredentialFile)
	if string(again) != string(cred) {
		t.Fatal("a restart made a new link credential")
	}
	if after, err := sc.Get(ctx); err != nil || after.Revision != before.Revision {
		t.Fatalf("a restart committed the slice again: %v %v", after, err)
	}
	if _, err := h.Client(hubtest.MemberToken).Call(ctx, "magpie.spaces", "Spaces.list", nil); err != nil {
		t.Fatalf("a member lists spaces after a restart: %v", err)
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

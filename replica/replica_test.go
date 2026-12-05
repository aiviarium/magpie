package replica_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api/apitest"
	"github.com/aiviarium/magpie/documents"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/replica"
)

// bun is the Bun for the test: $MAGPIE_BUN, or bun on $PATH. The test
// skips without Bun BunVersion.
func bun(t *testing.T) string {
	b := os.Getenv("MAGPIE_BUN")
	if b == "" {
		b, _ = exec.LookPath("bun")
	}
	if err := replica.CheckBun(b); err != nil {
		t.Skip(err)
	}
	return b
}

// The embedded bundle on real Bun: a server-side edit goes through the
// replica, is written to the document's rows, and reads back; after the
// replica is restarted, the document loads from those rows.
func TestReplica(t *testing.T) {
	b := bun(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	d, err := documents.New(documents.Options{Pool: pool, Platform: apitest.NewFake().Open()})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Read(ctx, [16]byte{}, documents.FormatMarkdown, nil); err == nil || !strings.Contains(err.Error(), "need Bun") {
		t.Fatalf("without a replica: %v", err)
	}
	dir := t.TempDir()
	start := func() (stop func()) {
		r := replica.New(replica.Options{Bun: b, Dir: dir, Table: d.TableFacet, Grace: time.Second})
		d.SetLink(r)
		rctx, rcancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = r.Run(rctx)
		}()
		return func() { rcancel(); <-done }
	}
	stop := start()

	doc, err := d.Create(ctx, documents.NewDocument{Parent: "space://0123456789abcdef0123456789abcdef", Title: "Plan", CreatedBy: "user:ada"})
	if err != nil {
		t.Fatal(err)
	}
	op, _ := json.Marshal(map[string]any{"append": map[string]any{"markdown": "# Launch\n\nShip the replica."}})
	if _, err := d.Edit(ctx, doc.ID, documents.Who{Principal: "user:ada", Name: "Ada"}, []documents.EditOp{op}); err != nil {
		t.Fatal(err)
	}
	rows := 0
	if err := d.Load(ctx, doc.ID, func(documents.Row) error { rows++; return nil }); err != nil || rows == 0 {
		t.Fatalf("the edit was not written: %d rows, %v", rows, err)
	}
	read := func() string {
		t.Helper()
		md, _, err := d.Read(ctx, doc.ID, documents.FormatMarkdown, nil)
		if err != nil {
			t.Fatal(err)
		}
		return md
	}
	if md := read(); !strings.Contains(md, "# Launch") || !strings.Contains(md, "Ship the replica.") {
		t.Fatalf("read back: %q", md)
	}

	stop()
	stop = start()
	defer stop()
	if md := read(); !strings.Contains(md, "Ship the replica.") {
		t.Fatalf("after a restart: %q", md)
	}
}

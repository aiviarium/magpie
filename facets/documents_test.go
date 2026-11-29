package facets_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/value"
	"github.com/aiviarium/sparrow/go/wire"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/apitest"
	"github.com/aiviarium/rookery/platform/documents"
	"github.com/aiviarium/rookery/platform/exthost"
	"github.com/aiviarium/rookery/platform/facets"
	"github.com/aiviarium/rookery/platform/pgtest"
)

func TestDocumentsImplementsInterface(t *testing.T) {
	docs, err := documents.New(documents.Options{Platform: apitest.NewFake().Open(), Pool: &pgxpool.Pool{}})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: apitest.NewFake().Open(), Documents: docs,
		Caller: func(context.Context, *session.ServerCall) api.Actor { return api.System }})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		if f.Def.Name == "rookery.documents" {
			conform.AssertImplements(t, f, interfaces.Documents)
			return
		}
	}
	t.Fatal("no rookery.documents")
}

// hostLink is the current extension host, swapped on a restart.
type hostLink struct{ h atomic.Pointer[exthost.Host] }

func (l *hostLink) Session(ctx context.Context) (*session.Session, error) {
	h := l.h.Load()
	if h == nil {
		return nil, errors.New("no host")
	}
	return h.Session(ctx)
}

// docEnv runs rookery.documents on a node, with its replica in Bun
// (host/test/documents/serve.ts) and its tables in Postgres.
type docEnv struct {
	t      *testing.T
	ctx    context.Context
	bun    string
	host   string
	pool   *pgxpool.Pool
	p      api.Facilities
	docs   *documents.Documents
	link   *hostLink
	client *node.Node
	ty     *sval.Types
}

func newDocEnv(t *testing.T) *docEnv {
	t.Helper()
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun is not installed")
	}
	url := pgtest.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	host, err := filepath.Abs("../../host")
	if err != nil {
		t.Fatal(err)
	}
	p := apitest.NewFake().Open()
	link := &hostLink{}
	docs, err := documents.New(documents.Options{Pool: pool, Platform: p, Link: link})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := facets.Build(facets.Deps{Platform: p, Documents: docs, Caller: func(_ context.Context, call *session.ServerCall) api.Actor {
		pr, _ := call.Principal()
		return api.Actor{Principal: pr}
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := node.New(node.Options{ID: "rookery"})
	var def *node.Facet
	for _, f := range fs {
		if _, err := srv.Add(ctx, f); err != nil {
			t.Fatal(err)
		}
		if f.Def.Name == "rookery.documents" {
			def = f
		}
	}
	c, s := mem.Pipe(mem.Options{})
	go func() { _ = srv.Serve(ctx, s, nil) }()
	client := node.New(node.Options{})
	if err := client.Connect(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return &docEnv{t: t, ctx: ctx, bun: bun, host: host, pool: pool, p: p, docs: docs, link: link, client: client, ty: sval.New(&def.Def)}
}

// start runs an extension host with only the documents built-in; the
// function it returns stops it, as rookery serve does: GoAway, then the
// grace.
func (e *docEnv) start() func() {
	e.t.Helper()
	h := exthost.New(exthost.Options{
		Command: func(ctx context.Context) (*exec.Cmd, error) {
			cmd := exec.CommandContext(ctx, e.bun, "test/documents/serve.ts")
			cmd.Dir = e.host
			cmd.Env = append(os.Environ(), `ROOKERY_DOC_TUNING={"compactAfter":5,"indexDelay":20,"indexMax":100}`)
			return cmd, nil
		},
		ServeFacets: func() ([]*node.Facet, error) {
			f, err := e.docs.TableFacet()
			return []*node.Facet{f}, err
		},
		Grace: 5 * time.Second,
		Log:   slog.New(slog.NewTextHandler(testWriter{e.t}, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	e.link.h.Store(h)
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	wctx, wcancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer wcancel()
	if _, err := h.Session(wctx); err != nil {
		cancel()
		e.t.Fatalf("the extension host did not start: %v", err)
	}
	var once atomic.Bool
	stop := func() {
		if once.Swap(true) {
			return
		}
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			e.t.Error("the extension host did not stop")
		}
	}
	e.t.Cleanup(stop)
	return stop
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func (e *docEnv) call(as, method string, in any) (any, error) {
	e.t.Helper()
	o := &session.CallOptions{Metadata: wire.Metadata{}}
	o.Metadata.SetPrincipal(as)
	cc, err := e.client.Open(e.ctx, "rookery.documents", "Documents."+method, in, o)
	if err != nil {
		return nil, err
	}
	return cc.Response(e.ctx)
}

func (e *docEnv) must(as, method string, in any) any {
	e.t.Helper()
	out, err := e.call(as, method, in)
	if err != nil {
		e.t.Fatalf("%s as %s: %v", method, as, err)
	}
	return out
}

func (e *docEnv) fields(typ string, v any) map[string]any {
	e.t.Helper()
	m, err := e.ty.Fields(typ, v)
	if err != nil {
		e.t.Fatal(err)
	}
	return m
}

func (e *docEnv) markdown(as string, id [16]byte) string {
	e.t.Helper()
	out := e.must(as, "read", e.ty.MustStruct("ReadDocument", map[string]any{"id": value.UUID(id), "format": e.ty.Enum("Format.markdown")}))
	_, c := e.ty.Variant("Content", e.fields("DocumentContent", out)["content"])
	s, _ := c.(string)
	return s
}

// eventually waits for cond, for at most 15 s.
func (e *docEnv) eventually(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// updates makes Yjs updates with Bun (host/test/documents/updates.ts):
// each inserts a paragraph with its text, by its own client.
func (e *docEnv) updates(texts map[int]string) map[int][]byte {
	e.t.Helper()
	args := []string{"test/documents/updates.ts"}
	order := make([]int, 0, len(texts))
	for id, s := range texts {
		args = append(args, strconv.Itoa(id)+":"+s)
		order = append(order, id)
	}
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.bun, args...)
	cmd.Dir = e.host
	out, err := cmd.Output()
	if err != nil {
		e.t.Fatalf("updates.ts: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	got := map[int][]byte{}
	for i, id := range order {
		b, err := base64.StdEncoding.DecodeString(lines[i])
		if err != nil {
			e.t.Fatal(err)
		}
		got[id] = b
	}
	return got
}

// syncer is a client of Documents.sync: it sends Yjs messages and keeps
// those it gets.
type syncer struct {
	t        *testing.T
	cc       *session.ClientCall
	w        *session.ByteWriter
	readOnly bool
	got      chan []byte
	ended    chan struct{}
}

func (e *docEnv) sync(as string, id [16]byte) *syncer {
	e.t.Helper()
	o := &session.CallOptions{Metadata: wire.Metadata{}}
	o.Metadata.SetPrincipal(as)
	cc, err := e.client.Open(e.ctx, "rookery.documents", "Documents.sync",
		e.ty.MustStruct("SyncRequest", map[string]any{"id": value.UUID(id), "data": value.Token(1)}), o)
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := cc.Response(e.ctx)
	if err != nil {
		e.t.Fatalf("sync as %s: %v", as, err)
	}
	m := e.fields("SyncStream", out)
	tok, _ := m["data"].(value.Token)
	s := &syncer{t: e.t, cc: cc, w: cc.Writer(e.ctx, 1), readOnly: m["readOnly"] == true, got: make(chan []byte, 256), ended: make(chan struct{})}
	r := bufio.NewReader(cc.Reader(uint64(tok)))
	go func() {
		defer close(s.ended)
		for {
			n, err := binary.ReadUvarint(r)
			if err != nil {
				return
			}
			msg := make([]byte, n)
			if _, err := io.ReadFull(r, msg); err != nil {
				return
			}
			s.got <- msg
		}
	}()
	return s
}

func (s *syncer) send(msg []byte) {
	s.t.Helper()
	if _, err := s.w.Write(append(binary.AppendUvarint(nil, uint64(len(msg))), msg...)); err != nil {
		s.t.Fatal(err)
	}
}

// next is the next message of a type (and sync kind, for sync), skipping
// others.
func (s *syncer) next(typ, kind byte) []byte {
	s.t.Helper()
	timeout := time.After(15 * time.Second)
	for {
		select {
		case m := <-s.got:
			if len(m) >= 2 && m[0] == typ && (typ != 0 || m[1] == kind) {
				return m
			}
		case <-s.ended:
			s.t.Fatalf("the sync stream ended waiting for message %d/%d", typ, kind)
		case <-timeout:
			s.t.Fatalf("no message %d/%d", typ, kind)
		}
	}
}

func step1() []byte { return []byte{0, 0, 1, 0} } // an empty state vector

func update(u []byte) []byte {
	return append(append([]byte{0, 2}, binary.AppendUvarint(nil, uint64(len(u)))...), u...)
}

func TestDocumentsLive(t *testing.T) {
	e := newDocEnv(t)
	stop := e.start()
	const (
		ada = "user:ada" // seen first: an administrator
		mo  = "user:mo"  // use on the project
		vi  = "user:vi"  // view on the project
		zed = "user:zed" // nothing
	)
	parent := "project://p1"
	for _, g := range []api.ResourceGrant{{Resource: parent, Principal: mo, Level: api.LevelUse}, {Resource: parent, Principal: vi, Level: api.LevelView}} {
		if _, err := e.p.Access().Grant(e.ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	info := e.fields("DocumentInfo", e.must(ada, "create", e.ty.MustStruct("CreateDocument", map[string]any{"parent": parent, "title": "Plan",
		"content": e.ty.MustUnion("Content", "markdown", "# Plan")})))
	id, _ := info["id"].(value.UUID)
	if info["uri"] != documents.URI(id) {
		t.Fatalf("%v", info)
	}
	_, err := e.call(zed, "create", e.ty.MustStruct("CreateDocument", map[string]any{"parent": parent, "title": "x"}))
	wantCode(t, "making one without use on the parent", err, status.PermissionDenied)
	_, err = e.call(zed, "get", value.UUID(id))
	wantCode(t, "a document one cannot see", err, status.NotFound)
	if got := e.markdown(vi, id); got != "# Plan\n" {
		t.Fatalf("read %q", got)
	}

	// Two clients converge through rookery.documents; the one with view only is refused.
	u := e.updates(map[int]string{101: "from A", 102: "from V", 200: "x0", 201: "x1", 202: "x2", 203: "x3", 204: "x4", 205: "x5"})
	a, b, v := e.sync(mo, id), e.sync(ada, id), e.sync(vi, id)
	if a.readOnly || b.readOnly || !v.readOnly {
		t.Fatalf("read-only: %v %v %v", a.readOnly, b.readOnly, v.readOnly)
	}
	if m := v.next(2, 0); len(m) < 2 {
		t.Fatal("no read-only notice")
	}
	for _, s := range []*syncer{a, b, v} {
		s.next(0, 0) // the server's state vector
		s.send(step1())
		s.next(0, 1)
	}
	a.send(update(u[101]))
	if got := b.next(0, 2); string(got) != string(update(u[101])) {
		t.Fatal("b got another update")
	}
	v.next(0, 2)
	v.send(update(u[102]))
	v.send(step1()) // answered after the update was handled
	v.next(0, 1)
	md := e.markdown(mo, id)
	if !strings.Contains(md, "from A") || strings.Contains(md, "from V") {
		t.Fatalf("after the updates: %q", md)
	}

	// Server-side edits: merged with the live ones, refused with view only.
	edit := func(as string, op value.Union) error {
		_, err := e.call(as, "edit", e.ty.MustStruct("EditDocument", map[string]any{"id": value.UUID(id), "ops": []any{op}}))
		return err
	}
	appendMd := e.ty.MustUnion("EditOp", "append", e.ty.MustUnion("Content", "markdown", "## Added"))
	wantCode(t, "an edit with view only", edit(vi, appendMd), status.PermissionDenied)
	if err := edit(mo, appendMd); err != nil {
		t.Fatal(err)
	}
	a.next(0, 2)
	err = edit(mo, e.ty.MustUnion("EditOp", "insert", e.ty.MustStruct("InsertAt", map[string]any{"after": "nope", "content": e.ty.MustUnion("Content", "text", "x")})))
	wantCode(t, "inserting after a missing heading", err, status.InvalidArgument)

	// A named version, then a restore of it.
	ver := e.fields("Version", e.must(mo, "saveVersion", e.ty.MustStruct("SaveVersion", map[string]any{"id": value.UUID(id), "name": "v1"})))
	before := e.markdown(mo, id)

	// Compaction: past five appends the updates fold into the snapshot.
	for i := 200; i <= 205; i++ {
		a.send(update(u[i]))
	}
	e.eventually("a compaction", func() bool {
		var seq, n int64
		err := e.pool.QueryRow(e.ctx, `SELECT snapshot_seq, (SELECT count(*) FROM rookery.document_updates WHERE document_id = $1)
			FROM rookery.documents WHERE id = $1`, [16]byte(id)).Scan(&seq, &n)
		return err == nil && seq > 0 && n < 5 && strings.Contains(e.markdown(mo, id), "x5")
	})
	e.must(mo, "restore", e.ty.MustStruct("RestoreVersion", map[string]any{"id": value.UUID(id), "version": ver["id"]}))
	if got := e.markdown(mo, id); got != before {
		t.Fatalf("restored %q, want %q", got, before)
	}
	vs, _ := e.must(vi, "versions", value.UUID(id)).([]any)
	kinds := map[string]bool{}
	for _, x := range vs {
		kinds[e.ty.EnumName(e.fields("Version", x)["kind"])] = true
	}
	if !kinds["named"] || !kinds["restore"] {
		t.Fatalf("versions %v", kinds)
	}

	// GoAway ends the sync streams; a new host loads the document from the tables.
	stop()
	for _, s := range []*syncer{a, b, v} {
		select {
		case <-s.ended:
		case <-time.After(10 * time.Second):
			t.Fatal("a sync stream outlived the host")
		}
	}
	e.start()
	if got := e.markdown(ada, id); got != before {
		t.Fatalf("after a restart %q, want %q", got, before)
	}
	c := e.sync(mo, id)
	c.next(0, 0)
	c.send(step1())
	c.next(0, 1)

	out := e.must(zed, "convert", e.ty.MustStruct("Convert", map[string]any{"content": e.ty.MustUnion("Content", "markdown", "# A\n\nb"),
		"to": e.ty.Enum("Format.text")}))
	if _, x := e.ty.Variant("Content", out); x != "A\nb" {
		t.Fatalf("converted %v", x)
	}
	pm := e.must(zed, "convert", e.ty.MustStruct("Convert", map[string]any{"content": e.ty.MustUnion("Content", "markdown", "# A"),
		"to": e.ty.Enum("Format.prosemirror")}))
	back := e.must(zed, "convert", e.ty.MustStruct("Convert", map[string]any{"content": pm, "to": e.ty.Enum("Format.markdown")}))
	if _, x := e.ty.Variant("Content", back); x != "# A\n" {
		t.Fatalf("converted back %v", x)
	}

	_, err = e.call(mo, "delete", value.UUID(id))
	wantCode(t, "a delete with use", err, status.PermissionDenied)
	e.must(ada, "delete", value.UUID(id))
	_, err = e.call(ada, "get", value.UUID(id))
	wantCode(t, "a deleted document", err, status.NotFound)
}

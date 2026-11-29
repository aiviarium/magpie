package documents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/wire"

	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// ReplicaName is the facet the extension host's documents built-in
// publishes on its pipe session (host/src/documents/facet.ts):
//
//	sync: stream(bytes) -> stream(bytes)  y-protocols messages, with the metadata doc, write, who and name
//	read(Read) -> Rendered               content as markdown, text or prosemirror (JSON text)
//	edit(Edit) -> uint                   blocks after the edits, which are JSON text; answers once written
//	convert(Convert) -> string           content, as {"markdown": …} JSON text, in another format
//	initial(string) -> bytes             a first Yjs state from content JSON text ("" for one empty paragraph)
//	state(doc) -> bytes                  the live state
//	restore(Restore) -> uint             makes a state the content again, as an edit
//	close(doc) -> unit                   drops the live replica, as when the document is deleted
//	flush(doc) -> unit                   writes the indexes and compacts now
const ReplicaName = "rookery.ext.documents"

// ErrNoReplica means the extension host is not there to serve documents.
var ErrNoReplica = errors.New("the documents' replica in the extension host is not running")

// Content is a document's content in one format, as JSON:
// {"markdown": "…"}, {"prosemirror": {…}} or {"text": "…"}.
type Content = json.RawMessage

// Formats of content.
const (
	FormatMarkdown    = "markdown"
	FormatProseMirror = "prosemirror"
	FormatText        = "text"
)

// replica is the extension host's session and the facet the replica
// publishes there.
type replica struct {
	s *session.Session
	f *schema.Facet
	t *sval.Types
}

func (d *Documents) replica(ctx context.Context) (*replica, error) {
	if d.link == nil {
		return nil, session.Errorf(status.Unavailable, "%v", ErrNoReplica)
	}
	s, err := d.link.Session(ctx)
	if err != nil {
		return nil, session.Errorf(status.Unavailable, "%v: %v", ErrNoReplica, err)
	}
	f := s.PeerFacet(ReplicaName)
	if f == nil {
		return nil, session.Errorf(status.Unavailable, "%v: the extension host publishes no %s", ErrNoReplica, ReplicaName)
	}
	return &replica{s: s, f: f, t: sval.New(f)}, nil
}

func (r *replica) method(name string) (uint64, error) {
	for _, svc := range r.f.Services {
		for _, m := range svc.Methods {
			if m.Name == name {
				return m.ID, nil
			}
		}
	}
	return 0, session.Errorf(status.Unimplemented, "%s has no method %s", ReplicaName, name)
}

func (r *replica) unary(ctx context.Context, method string, in any) (any, error) {
	id, err := r.method(method)
	if err != nil {
		return nil, err
	}
	return r.s.Unary(ctx, r.f.ID, id, in, nil)
}

func (r *replica) str(typ string, fields map[string]any) (any, error) {
	return r.t.Struct(typ, fields)
}

// Who is who acts on a document's content: recorded with its updates and
// versions, and shown to the people in the document.
type Who struct {
	Principal string // user:<sub>, plugin:<id> or node:<id>
	Name      string
}

// Read renders a document, or a saved state of it, in a format: the text
// for markdown and text, JSON text for prosemirror. It also answers how
// many blocks the content has.
func (d *Documents) Read(ctx context.Context, id [16]byte, format string, state []byte) (string, uint64, error) {
	r, err := d.replica(ctx)
	if err != nil {
		return "", 0, err
	}
	f := map[string]any{"doc": ids.Hex(id), "format": format}
	if state != nil {
		f["state"] = state
	}
	in, err := r.str("Read", f)
	if err != nil {
		return "", 0, err
	}
	out, err := r.unary(ctx, "read", in)
	if err != nil {
		return "", 0, err
	}
	m, err := r.t.Fields("Rendered", out)
	if err != nil {
		return "", 0, err
	}
	return sval.String(m, "content"), sval.Uint(m, "blocks"), nil
}

// EditOp is one server-side edit, as JSON:
// {"replace": content}, {"append": content}, {"insert": {"after": heading, "content": content}}
// or {"setSection": {"heading": heading, "content": content}}.
type EditOp = json.RawMessage

// Edit edits a document as who, merged with live edits, and answers how
// many blocks it has after. It answers once the edit is written.
func (d *Documents) Edit(ctx context.Context, id [16]byte, who Who, ops []EditOp) (uint64, error) {
	r, err := d.replica(ctx)
	if err != nil {
		return 0, err
	}
	b, err := json.Marshal(ops)
	if err != nil {
		return 0, err
	}
	in, err := r.str("Edit", map[string]any{"doc": ids.Hex(id), "who": who.Principal, "name": who.Name, "ops": string(b)})
	if err != nil {
		return 0, err
	}
	out, err := r.unary(ctx, "edit", in)
	n, _ := out.(uint64)
	return n, err
}

// Convert converts content to another format, with no document.
func (d *Documents) Convert(ctx context.Context, c Content, to string) (Content, error) {
	r, err := d.replica(ctx)
	if err != nil {
		return nil, err
	}
	in, err := r.str("Convert", map[string]any{"content": string(c), "to": to})
	if err != nil {
		return nil, err
	}
	out, err := r.unary(ctx, "convert", in)
	if err != nil {
		return nil, err
	}
	s, _ := out.(string)
	return Content(s), nil
}

// Initial is the first Yjs state of a new document with some content, or
// with one empty paragraph for nil, so editors that open it at once don't
// each add a first paragraph of their own.
func (d *Documents) Initial(ctx context.Context, c Content) ([]byte, error) {
	r, err := d.replica(ctx)
	if err != nil {
		return nil, err
	}
	out, err := r.unary(ctx, "initial", string(c))
	b, _ := out.([]byte)
	return b, err
}

// State is a document's live state, in Yjs's update format.
func (d *Documents) State(ctx context.Context, id [16]byte) ([]byte, error) {
	r, err := d.replica(ctx)
	if err != nil {
		return nil, err
	}
	out, err := r.unary(ctx, "state", ids.Hex(id))
	b, _ := out.([]byte)
	return b, err
}

// SaveVersion saves the live state as a version.
func (d *Documents) SaveVersion(ctx context.Context, id [16]byte, kind, name, by string) (Version, error) {
	st, err := d.State(ctx, id)
	if err != nil {
		return Version{}, err
	}
	return d.AddVersion(ctx, id, kind, name, st, by)
}

// Restore makes a version the document's content again. The state before
// is saved first, as a restore version, which it returns.
func (d *Documents) Restore(ctx context.Context, id, version [16]byte, who Who) (Version, error) {
	_, data, err := d.Version(ctx, id, version)
	if err != nil {
		return Version{}, err
	}
	before, err := d.SaveVersion(ctx, id, VersionRestore, "", who.Principal)
	if err != nil {
		return Version{}, err
	}
	r, err := d.replica(ctx)
	if err != nil {
		return Version{}, err
	}
	in, err := r.str("Restore", map[string]any{"doc": ids.Hex(id), "who": who.Principal, "name": who.Name, "state": data})
	if err != nil {
		return Version{}, err
	}
	if _, err := r.unary(ctx, "restore", in); err != nil {
		return Version{}, err
	}
	return before, nil
}

// CloseReplica drops a document's live replica, if one runs.
func (d *Documents) CloseReplica(ctx context.Context, id [16]byte) error {
	r, err := d.replica(ctx)
	if err != nil {
		return err
	}
	_, err = r.unary(ctx, "close", ids.Hex(id))
	return err
}

// Flush writes a live document's indexes and compacts it now.
func (d *Documents) Flush(ctx context.Context, id [16]byte) error {
	r, err := d.replica(ctx)
	if err != nil {
		return err
	}
	_, err = r.unary(ctx, "flush", ids.Hex(id))
	return err
}

// Sync is an open live-editing stream to the replica: y-protocols
// messages, one per item, both ways.
type Sync struct {
	cc *session.ClientCall
}

// OpenSync opens a document's sync stream as who; write false makes the
// replica refuse the caller's updates (it says so with an auth message).
func (d *Documents) OpenSync(ctx context.Context, id [16]byte, who Who, write bool) (*Sync, error) {
	r, err := d.replica(ctx)
	if err != nil {
		return nil, err
	}
	mid, err := r.method("sync")
	if err != nil {
		return nil, err
	}
	w := ""
	if write {
		w = "1"
	}
	md := wire.Metadata{
		wire.TextKey("doc"):   cbor.AppendText(nil, ids.Hex(id)),
		wire.TextKey("write"): cbor.AppendText(nil, w),
		wire.TextKey("who"):   cbor.AppendText(nil, who.Principal),
		wire.TextKey("name"):  cbor.AppendText(nil, who.Name),
	}
	cc, err := r.s.Call(ctx, r.f.ID, mid, nil, &session.CallOptions{Metadata: md})
	if err != nil {
		return nil, err
	}
	return &Sync{cc: cc}, nil
}

// Send sends one message to the replica.
func (s *Sync) Send(ctx context.Context, msg []byte) error { return s.cc.Send(ctx, msg) }

// Recv returns the next message from the replica, io.EOF when it ended.
func (s *Sync) Recv(ctx context.Context) ([]byte, error) {
	v, err := s.cc.Recv(ctx)
	if err != nil {
		return nil, err
	}
	b, ok := v.([]byte)
	if !ok {
		return nil, fmt.Errorf("the replica sent a %T, not bytes", v)
	}
	return b, nil
}

// CloseSend ends what the caller sends; the replica then ends its half.
func (s *Sync) CloseSend() error { return s.cc.CloseSend(nil) }

// Cancel ends the stream at once.
func (s *Sync) Cancel() { _ = s.cc.Cancel(status.Cancelled) }

package facets

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/documents"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// rookery.documents: a document is attached to an entity and inherits its
// grants. View reads and syncs it read-only, use edits it, renames it and
// saves or restores versions, manage deletes it. Making one needs use on
// the entity, except for a plugin attaching it to an entity of its own
// scheme. Go keeps the records and decides; the extension host's replica
// does what needs Yjs.
type documentsFacet struct{ base }

func buildDocuments(d Deps) (*node.Facet, error) {
	if d.Documents == nil {
		return nil, nil
	}
	f := &documentsFacet{newBase(d, interfaces.Documents, "rookery.documents")}
	return f.bind(interfaces.Documents, "rookery.documents", map[string]handler{
		"Documents.create":      f.create,
		"Documents.get":         f.get,
		"Documents.list":        f.list,
		"Documents.update":      f.update,
		"Documents.delete":      f.delete,
		"Documents.read":        f.read,
		"Documents.edit":        f.edit,
		"Documents.sync":        f.sync,
		"Documents.versions":    f.versions,
		"Documents.saveVersion": f.saveVersion,
		"Documents.restore":     f.restore,
		"Documents.convert":     f.convert,
	})
}

// syncToken is the byte token a sync's messages go out on.
const syncToken = 1

// maxSyncMessage is the largest Yjs message relayed, either way.
const maxSyncMessage = 32 << 20

func (f *documentsFacet) info(doc documents.Document, l api.Level) value.Struct {
	m := map[string]any{"id": value.UUID(doc.ID), "uri": doc.URI(), "title": doc.Title, "parent": doc.Parent, "rank": doc.Rank,
		"createdAt": doc.CreatedAt, "createdBy": doc.CreatedBy, "updatedAt": doc.UpdatedAt, "level": f.levelOut(l)}
	if doc.Space != nil {
		m["space"] = value.UUID(*doc.Space)
	}
	return f.mustStruct("DocumentInfo", m)
}

// open is a document the caller holds at least l on. One they cannot see
// is not found; one they see without l is denied.
func (f *documentsFacet) open(ctx context.Context, c caller, v any, l api.Level) (documents.Document, api.Level, error) {
	id, ok := uuidIn(v)
	if !ok {
		return documents.Document{}, 0, invalid("a document's id is a UUID")
	}
	doc, err := f.d.Documents.Get(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return doc, 0, f.t.NotFound("document", ids.Hex(id))
	}
	if err != nil {
		return doc, 0, err
	}
	have, err := f.level(ctx, c, doc.URI())
	if err != nil {
		return doc, 0, err
	}
	if have < api.LevelView {
		return doc, 0, f.t.NotFound("document", ids.Hex(id))
	}
	if have < l {
		return doc, have, f.denied(doc.URI(), l)
	}
	return doc, have, nil
}

func (c caller) who() documents.Who { return documents.Who{Principal: c.by()} }

// ownScheme reports whether an entity is of the calling plugin's own
// scheme: <plugin> or <plugin>.<more>.
func (c caller) ownScheme(uri string) bool {
	if c.Plugin == "" {
		return false
	}
	scheme, _, ok := strings.Cut(uri, "://")
	return ok && (scheme == c.Plugin || strings.HasPrefix(scheme, c.Plugin+"."))
}

func (f *documentsFacet) create(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CreateDocument")
	if err != nil {
		return nil, err
	}
	parent := sval.String(in, "parent")
	if !strings.Contains(parent, "://") {
		return nil, invalid("a document's parent is an entity's URI")
	}
	if !c.ownScheme(parent) {
		if err := f.need(ctx, c, parent, api.LevelUse); err != nil {
			return nil, err
		}
	}
	n := documents.NewDocument{Parent: parent, Title: sval.String(in, "title"), Plugin: c.Plugin, CreatedBy: c.by()}
	if s, ok := uuidIn(in["space"]); ok {
		n.Space = &s
	}
	if in["content"] != nil {
		content, err := f.contentIn(in["content"])
		if err != nil {
			return nil, err
		}
		if n.Initial, err = f.d.Documents.Initial(ctx, content); err != nil {
			return nil, err
		}
	} else if st, err := f.d.Documents.Initial(ctx, nil); err == nil {
		n.Initial = st
	} else {
		// Without the replica the first editor adds the first paragraph.
		f.d.Log.Warn("a document is made with no first state", "err", err)
	}
	doc, err := f.d.Documents.Create(ctx, n)
	if err != nil {
		return nil, err
	}
	return f.info(doc, api.LevelManage), nil
}

func (f *documentsFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	doc, l, err := f.open(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	return f.info(doc, l), nil
}

func (f *documentsFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	parent, _ := in.(string)
	docs, err := f.d.Documents.List(ctx, parent)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(docs))
	for _, doc := range docs {
		l, err := f.level(ctx, c, doc.URI())
		if err != nil {
			return nil, err
		}
		if l >= api.LevelView {
			out = append(out, f.info(doc, l))
		}
	}
	return out, nil
}

func (f *documentsFacet) update(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateDocument")
	if err != nil {
		return nil, err
	}
	doc, l, err := f.open(ctx, c, in["id"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	var m documents.Move
	if p, ok := in["parent"].(string); ok && p != doc.Parent {
		if err := f.mayMove(ctx, c, doc, l, p); err != nil {
			return nil, err
		}
		m.Parent = p
	}
	for k, to := range map[string]**[16]byte{"after": &m.After, "before": &m.Before} {
		if in[k] == nil {
			continue
		}
		id, ok := uuidIn(in[k])
		if !ok {
			return nil, invalid("a document's id is a UUID")
		}
		*to = &id
	}
	if m.Parent != "" || m.After != nil || m.Before != nil {
		if doc, err = f.d.Documents.Move(ctx, doc.ID, m, c.by()); err != nil {
			return nil, err
		}
	}
	if t, ok := in["title"].(string); ok {
		if doc, err = f.d.Documents.Rename(ctx, doc.ID, t, c.by()); err != nil {
			return nil, err
		}
	}
	return f.info(doc, l), nil
}

// mayMove checks the caller, who holds l on a page, may move it under
// parent: use on the new parent, and manage on the page when that takes
// it to another space, where other people's grants reach it.
func (f *documentsFacet) mayMove(ctx context.Context, c caller, doc documents.Document, l api.Level, parent string) error {
	if !documents.IsPage(doc.Parent) || !documents.IsPage(parent) {
		return invalid("only a page moves to another parent: a document attached to a space or a document, to a space or a document")
	}
	if err := f.need(ctx, c, parent, api.LevelUse); err != nil {
		return err
	}
	space, err := f.d.Documents.PageSpace(ctx, parent)
	if err != nil {
		return err
	}
	if (space == nil) != (doc.Space == nil) || (space != nil && *space != *doc.Space) {
		if l < api.LevelManage {
			return f.denied(doc.URI(), api.LevelManage)
		}
	}
	return nil
}

func (f *documentsFacet) delete(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	doc, _, err := f.open(ctx, c, in, api.LevelManage)
	if code(err) == status.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := f.d.Documents.CloseReplica(ctx, doc.ID); err != nil && code(err) != status.Unavailable {
		f.d.Log.Warn("cannot close a deleted document's replica", "document", doc.URI(), "err", err)
	}
	_, err = f.d.Documents.Delete(ctx, doc.ID)
	return nil, err
}

func code(err error) status.Code {
	var se *session.Error
	if errors.As(err, &se) {
		return se.Code
	}
	return status.OK
}

func (f *documentsFacet) read(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "ReadDocument")
	if err != nil {
		return nil, err
	}
	doc, _, err := f.open(ctx, c, in["id"], api.LevelView)
	if err != nil {
		return nil, err
	}
	format := strings.TrimPrefix(f.t.EnumName(in["format"]), "Format.")
	var state []byte
	if vid, ok := uuidIn(in["version"]); ok {
		if _, state, err = f.d.Documents.Version(ctx, doc.ID, vid); err != nil {
			return nil, err
		}
		if state == nil {
			state = []byte{}
		}
	}
	s, _, err := f.d.Documents.Read(ctx, doc.ID, format, state)
	if err != nil {
		return nil, err
	}
	content, err := f.contentOut(format, s)
	if err != nil {
		return nil, err
	}
	return f.mustStruct("DocumentContent", map[string]any{"id": value.UUID(doc.ID), "title": doc.Title, "content": content}), nil
}

func (f *documentsFacet) edit(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "EditDocument")
	if err != nil {
		return nil, err
	}
	doc, _, err := f.open(ctx, c, in["id"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	l, _ := in["ops"].([]any)
	ops := make([]documents.EditOp, 0, len(l))
	for _, x := range l {
		op, err := f.editOpIn(x)
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	n, err := f.d.Documents.Edit(ctx, doc.ID, c.who(), ops)
	if err != nil {
		return nil, err
	}
	return f.mustStruct("Edited", map[string]any{"blocks": n}), nil
}

func (f *documentsFacet) versions(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	doc, _, err := f.open(ctx, c, in, api.LevelView)
	if err != nil {
		return nil, err
	}
	vs, err := f.d.Documents.Versions(ctx, doc.ID, 200)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(vs))
	for i, v := range vs {
		out[i] = f.versionOut(v)
	}
	return out, nil
}

func (f *documentsFacet) versionOut(v documents.Version) value.Struct {
	return f.mustStruct("Version", map[string]any{"id": value.UUID(v.ID), "document": value.UUID(v.Document), "name": opt(v.Name),
		"kind": f.t.Enum("VersionKind." + v.Kind), "createdAt": v.CreatedAt, "createdBy": v.CreatedBy, "size": v.Size})
}

func (f *documentsFacet) saveVersion(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "SaveVersion")
	if err != nil {
		return nil, err
	}
	doc, _, err := f.open(ctx, c, in["id"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	v, err := f.d.Documents.SaveVersion(ctx, doc.ID, documents.VersionNamed, sval.String(in, "name"), c.by())
	if err != nil {
		return nil, err
	}
	return f.versionOut(v), nil
}

func (f *documentsFacet) restore(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "RestoreVersion")
	if err != nil {
		return nil, err
	}
	doc, _, err := f.open(ctx, c, in["id"], api.LevelUse)
	if err != nil {
		return nil, err
	}
	vid, ok := uuidIn(in["version"])
	if !ok {
		return nil, invalid("a version's id is a UUID")
	}
	v, err := f.d.Documents.Restore(ctx, doc.ID, vid, c.who())
	if err != nil {
		return nil, err
	}
	return f.versionOut(v), nil
}

func (f *documentsFacet) convert(ctx context.Context, call *session.ServerCall, _ caller) (any, error) {
	in, err := f.input(call, "Convert")
	if err != nil {
		return nil, err
	}
	content, err := f.contentIn(in["content"])
	if err != nil {
		return nil, err
	}
	to := strings.TrimPrefix(f.t.EnumName(in["to"]), "Format.")
	out, err := f.d.Documents.Convert(ctx, content, to)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(out, &m); err != nil {
		return nil, fmt.Errorf("the replica converted to %q: %w", out, err)
	}
	raw, ok := m[to]
	if !ok {
		return nil, fmt.Errorf("the replica converted to %q, not %s", out, to)
	}
	if to == documents.FormatProseMirror {
		return f.contentOut(to, string(raw))
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	return f.contentOut(to, s)
}

// ---- sync

// sync answers with the document and whether the caller may only view it,
// then relays the Yjs messages both ways: each varuint-length-prefixed
// message the caller sends is one item to the replica, and each item back
// is one such message to the caller. It ends when the replica ends its
// half, as on GoAway, or when the caller ends theirs.
func (f *documentsFacet) sync(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "SyncRequest")
	if err != nil {
		return nil, err
	}
	doc, l, err := f.open(ctx, c, in["id"], api.LevelView)
	if err != nil {
		return nil, err
	}
	tok, ok := in["data"].(value.Token)
	if !ok {
		return nil, invalid("a sync's data is a byte stream")
	}
	write := l >= api.LevelUse
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s, err := f.d.Documents.OpenSync(ctx, doc.ID, c.who(), write)
	if err != nil {
		return nil, err
	}
	defer s.Cancel()
	out := f.mustStruct("SyncStream", map[string]any{"document": f.info(doc, l), "readOnly": !write, "data": value.Token(syncToken)})
	if err := call.Respond(ctx, out); err != nil {
		return nil, err
	}
	w := call.Writer(ctx, syncToken)
	up := make(chan error, 1)
	go func() {
		up <- relayUp(ctx, bufio.NewReader(readerCtx{ctx, call.Reader(uint64(tok))}), s)
	}()
	down := relayDown(ctx, s, w)
	if down == nil {
		return nil, w.Close()
	}
	cancel()
	if uerr := <-up; uerr != nil && down == io.EOF {
		return nil, uerr
	}
	if down == io.EOF {
		return nil, w.Close()
	}
	return nil, down
}

// relayUp sends the caller's messages to the replica until the caller
// ends its data, then ends what is sent.
func relayUp(ctx context.Context, r *bufio.Reader, s *documents.Sync) error {
	for {
		msg, err := readFrame(r)
		if err == io.EOF {
			return s.CloseSend()
		}
		if err != nil {
			return err
		}
		if err := s.Send(ctx, msg); err != nil {
			return err
		}
	}
}

// relayDown writes the replica's messages to the caller; nil once the
// replica ended its half.
func relayDown(ctx context.Context, s *documents.Sync, w io.Writer) error {
	var buf bytes.Buffer
	for {
		msg, err := s.Recv(ctx)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		buf.Reset()
		buf.Write(binary.AppendUvarint(nil, uint64(len(msg))))
		buf.Write(msg)
		if _, err := w.Write(buf.Bytes()); err != nil {
			return err
		}
	}
}

// readFrame reads one varuint-length-prefixed message; io.EOF at a clean
// end.
func readFrame(r *bufio.Reader) ([]byte, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		if err == io.EOF {
			return nil, io.EOF
		}
		return nil, invalid("a sync message's length: %v", err)
	}
	if n == 0 || n > maxSyncMessage {
		return nil, invalid("a sync message of %d bytes", n)
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, invalid("a sync message cut short: %v", err)
	}
	return msg, nil
}

// ---- content

// contentIn is a Content union as the replica's JSON.
func (f *documentsFacet) contentIn(v any) (documents.Content, error) {
	name, x := f.t.Variant("Content", v)
	switch name {
	case documents.FormatMarkdown, documents.FormatText:
		s, ok := x.(string)
		if !ok {
			return nil, invalid("%s content is a string", name)
		}
		return json.Marshal(map[string]string{name: s})
	case documents.FormatProseMirror:
		pm, err := f.valueIn(x)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{name: pm})
	}
	return nil, invalid("content is markdown, prosemirror or text")
}

// contentOut is content the replica rendered as a Content union: the text
// itself, or for prosemirror its JSON text.
func (f *documentsFacet) contentOut(format, s string) (value.Union, error) {
	if format != documents.FormatProseMirror {
		return f.t.Union("Content", format, s)
	}
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var pm any
	if err := d.Decode(&pm); err != nil {
		return value.Union{}, fmt.Errorf("the replica's ProseMirror JSON: %w", err)
	}
	return f.t.Union("Content", format, f.valueOut(jsonValue(pm)))
}

// jsonValue makes JSON's numbers ints where they are whole.
func jsonValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		fl, _ := x.Float64()
		return fl
	case []any:
		for i := range x {
			x[i] = jsonValue(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = jsonValue(x[k])
		}
	}
	return v
}

// editOpIn is an EditOp union as the replica's JSON.
func (f *documentsFacet) editOpIn(v any) (documents.EditOp, error) {
	name, x := f.t.Variant("EditOp", v)
	switch name {
	case "replace", "append":
		c, err := f.contentIn(x)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]json.RawMessage{name: c})
	case "insert", "setSection":
		typ, key := "InsertAt", "after"
		if name == "setSection" {
			typ, key = "SetSection", "heading"
		}
		m, err := f.t.Fields(typ, x)
		if err != nil {
			return nil, err
		}
		c, err := f.contentIn(m["content"])
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{name: map[string]any{key: sval.String(m, key), "content": c}})
	}
	return nil, invalid("an edit is replace, append, insert or setSection")
}

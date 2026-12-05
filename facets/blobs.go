package facets

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/blobs"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/messages"
)

// rookery.blobs: whoever put a blob reads and deletes it, and so do
// administrators, who don't read the files of direct and group
// conversations they aren't in. Whoever may read a message reads the
// files attached to it. A plugin's host half reaches the blobs it put, for
// whomever it served.
type blobsFacet struct{ base }

func buildBlobs(d Deps) (*node.Facet, error) {
	if d.Blobs == nil {
		return nil, nil
	}
	f := &blobsFacet{newBase(d, interfaces.Blobs, "rookery.blobs")}
	return f.bind(interfaces.Blobs, "rookery.blobs", map[string]handler{
		"Blobs.put":    f.put,
		"Blobs.get":    f.get,
		"Blobs.read":   f.read,
		"Blobs.delete": f.delete,
	})
}

// readToken is the byte token a read's data goes out on.
const readToken = 1

func (f *blobsFacet) out(b blobs.Blob) value.Struct {
	return f.mustStruct("BlobInfo", map[string]any{"id": value.UUID(b.ID), "name": b.Name, "contentType": b.ContentType,
		"size": b.Size, "sha256": b.SHA256, "createdAt": b.CreatedAt, "createdBy": b.CreatedBy})
}

func blobErr(err error) error {
	switch {
	case errors.Is(err, blobs.ErrTooLarge):
		return session.Errorf(status.ResourceExhausted, "%v", err)
	case errors.Is(err, blobs.ErrMismatch):
		return session.Errorf(status.DataLoss, "%v", err)
	case errors.Is(err, blobs.ErrRange):
		return session.Errorf(status.OutOfRange, "%v", err)
	}
	return err
}

func (c caller) mayReadBlob(b blobs.Blob) bool {
	switch {
	case c.admin:
		return true
	case c.Plugin != "":
		return b.Plugin == c.Plugin
	}
	return c.Principal != "" && b.CreatedBy == c.Principal
}

// readable returns a blob the caller may read, else not_found.
func (f *blobsFacet) readable(ctx context.Context, c caller, v any) (blobs.Blob, error) {
	id, ok := uuidIn(v)
	if !ok {
		return blobs.Blob{}, invalid("a blob's id is a UUID")
	}
	b, err := f.d.Blobs.Get(ctx, id)
	if err == nil && !f.mayRead(ctx, c, b) {
		err = f.t.NotFound("blob", ids.Hex(id))
	}
	return b, err
}

// mayRead reports whether the caller may read a blob: one they put,
// someone's picture, or a file attached to a message they may read.
// Administrators read the others too, except files attached to a direct
// or group conversation, which its members alone read.
func (b base) mayRead(ctx context.Context, c caller, bl blobs.Blob) bool {
	if c.admin && bl.CreatedBy != c.by() && b.privatelyAttached(ctx, bl.ID) {
		return b.attachedReadable(ctx, c, bl.ID)
	}
	return c.mayReadBlob(bl) || b.isAvatar(ctx, c, bl.ID) || b.attachedReadable(ctx, c, bl.ID)
}

// privatelyAttached reports whether a blob is attached to a message of a
// direct or group conversation; when that can't be told, it is.
func (b base) privatelyAttached(ctx context.Context, blob [16]byte) bool {
	if b.d.Messages == nil {
		return false
	}
	convs, err := b.d.Messages.Attached(ctx, blob)
	if err != nil {
		b.d.Log.Warn("cannot read which messages a blob is attached to", "blob", ids.Hex(blob), "err", err)
		return true
	}
	for _, conv := range convs {
		if conv.Kind != messages.KindChannel {
			return true
		}
	}
	return false
}

// isAvatar reports whether a blob is someone's picture, which the server's
// people may see.
func (b base) isAvatar(ctx context.Context, c caller, id [16]byte) bool {
	if c.Plugin != "" || !strings.HasPrefix(c.Principal, "user:") {
		return false
	}
	ok, err := b.d.Platform.Users().IsAvatar(ctx, id)
	return err == nil && ok
}

func (f *blobsFacet) put(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "BlobPut")
	if err != nil {
		return nil, err
	}
	tok, ok := in["data"].(value.Token)
	if !ok {
		return nil, invalid("a blob's data is a byte stream")
	}
	p := blobs.Put{Name: sval.String(in, "name"), ContentType: sval.String(in, "contentType"), By: c.by(), Plugin: c.Plugin}
	if s, ok := in["size"].(uint64); ok {
		p.Size = &s
	}
	if h, ok := in["sha256"].([]byte); ok {
		p.SHA256 = h
	}
	r := call.Reader(uint64(tok))
	b, err := f.d.Blobs.Put(ctx, p, readerCtx{ctx, r})
	if err != nil {
		return nil, blobErr(err)
	}
	return f.out(b), nil
}

// readerCtx reads a byte token under the call's context.
type readerCtx struct {
	ctx context.Context
	r   *session.ByteReader
}

func (r readerCtx) Read(p []byte) (int, error) { return r.r.ReadContext(r.ctx, p) }

func (f *blobsFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	b, err := f.readable(ctx, c, in)
	if err != nil {
		return nil, err
	}
	return f.out(b), nil
}

// read answers with the blob's record first, then sends the bytes on the
// output's token, so the caller can start reading at once.
func (f *blobsFacet) read(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "BlobRead")
	if err != nil {
		return nil, err
	}
	b, err := f.readable(ctx, c, in["id"])
	if err != nil {
		return nil, err
	}
	r, _, err := f.d.Blobs.Open(b, sval.Uint(in, "offset"), sval.Uint(in, "length"))
	if err != nil {
		return nil, blobErr(err)
	}
	defer r.Close()
	out := f.mustStruct("BlobData", map[string]any{"info": f.out(b), "data": value.Token(readToken)})
	if err := call.Respond(ctx, out); err != nil {
		return nil, err
	}
	w := call.Writer(ctx, readToken)
	if _, err := io.Copy(w, r); err != nil {
		return nil, err
	}
	return nil, w.Close()
}

func (f *blobsFacet) delete(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in)
	if !ok {
		return nil, invalid("a blob's id is a UUID")
	}
	b, err := f.d.Blobs.Get(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !c.mayReadBlob(b) {
		return nil, f.denied("blob://"+ids.Hex(id), api.LevelManage)
	}
	_, err = f.d.Blobs.Delete(ctx, id)
	f.audit(ctx, c, "blob.delete", "blob://"+ids.Hex(id), api.Values{"name": b.Name, "size": b.Size}, err)
	return nil, err
}

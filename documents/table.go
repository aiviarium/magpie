package documents

import (
	"context"
	"errors"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/platform/internal/codes"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// TableName is the facet Go serves the replica on the extension host's
// pipe session.
const TableName = "rookery.doctable"

// TableFacet is rookery.doctable, for the extension host's pipe session
// only (never the hub): it gives the replica a document's rows and keeps
// what it writes. Documents are named by their 32 hex digits.
//
//	load(doc) -> stream(Row)          the snapshot, then each update after it
//	append(Append) -> uint            the update's seq
//	compact(Compact) -> uint          the rows the document has now
//	index(Index) -> unit              what the content puts in the indexes
//	saveVersion(SaveVersion) -> unit  a version the replica saves by itself
//	lastVersionAt(doc) -> uint        when the newest version was saved, Unix ms, 0 for none
//
// It is built anew for each session, as facets are.
func (d *Documents) TableFacet() (*node.Facet, error) {
	b := node.NewFacet(TableName, "1.0.0")
	row := b.Struct("Row", node.Field("seq", node.Uint), node.Field("data", node.Bytes))
	appendIn := b.Struct("Append", node.Field("doc", node.String), node.Field("data", node.Bytes), node.Field("by", node.String))
	compactIn := b.Struct("Compact", node.Field("doc", node.String), node.Field("state", node.Bytes), node.Field("upto", node.Uint))
	indexIn := b.Struct("Index", node.Field("doc", node.String), node.Field("title", node.String), node.Field("text", node.String),
		node.Field("mentions", node.List(node.String)))
	versionIn := b.Struct("SaveVersion", node.Field("doc", node.String), node.Field("kind", node.String), node.Field("name", node.String),
		node.Field("state", node.Bytes), node.Field("by", node.String))
	svc := b.Service("Table")
	svc.Method("load", node.String, node.Stream(row), d.tableLoad)
	svc.Method("append", appendIn, node.Uint, d.tableAppend)
	svc.Method("compact", compactIn, node.Uint, d.tableCompact)
	svc.Method("index", indexIn, node.Unit, d.tableIndex)
	svc.Method("saveVersion", versionIn, node.Unit, d.tableSaveVersion)
	svc.Method("lastVersionAt", node.String, node.Uint, d.tableLastVersion, node.Idempotent())
	return b.Build()
}

func tableErr(err error) error {
	if err == nil {
		return nil
	}
	var se *session.Error
	if errors.As(err, &se) {
		return se
	}
	return &session.Error{Code: codes.Of(err), Message: err.Error()}
}

func docID(v any) ([16]byte, error) {
	s, _ := v.(string)
	id, ok := ids.Parse(s)
	if !ok {
		return id, session.Errorf(status.InvalidArgument, "%q is not a document id", s)
	}
	return id, nil
}

func structIn(call *session.ServerCall, n int) (value.Struct, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	s, ok := in.(value.Struct)
	if !ok || len(s) < n {
		return nil, session.Errorf(status.InvalidArgument, "want a struct of %d fields", n)
	}
	return s, nil
}

func (d *Documents) tableLoad(ctx context.Context, call *session.ServerCall) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	id, err := docID(in)
	if err != nil {
		return nil, err
	}
	return nil, tableErr(d.Load(ctx, id, func(r Row) error {
		return call.Send(ctx, value.Struct{0: r.Seq, 1: r.Data})
	}))
}

func (d *Documents) tableAppend(ctx context.Context, call *session.ServerCall) (any, error) {
	s, err := structIn(call, 3)
	if err != nil {
		return nil, err
	}
	id, err := docID(s[0])
	if err != nil {
		return nil, err
	}
	data, _ := s[1].([]byte)
	by, _ := s[2].(string)
	seq, err := d.Append(ctx, id, data, by)
	return seq, tableErr(err)
}

func (d *Documents) tableCompact(ctx context.Context, call *session.ServerCall) (any, error) {
	s, err := structIn(call, 3)
	if err != nil {
		return nil, err
	}
	id, err := docID(s[0])
	if err != nil {
		return nil, err
	}
	state, _ := s[1].([]byte)
	upto, _ := s[2].(uint64)
	n, err := d.Compact(ctx, id, state, upto)
	return n, tableErr(err)
}

func (d *Documents) tableIndex(ctx context.Context, call *session.ServerCall) (any, error) {
	s, err := structIn(call, 4)
	if err != nil {
		return nil, err
	}
	id, err := docID(s[0])
	if err != nil {
		return nil, err
	}
	ix := Index{}
	ix.Title, _ = s[1].(string)
	ix.Text, _ = s[2].(string)
	l, _ := s[3].([]any)
	for _, m := range l {
		if u, ok := m.(string); ok {
			ix.Mentions = append(ix.Mentions, u)
		}
	}
	return nil, tableErr(d.SetIndex(ctx, id, ix))
}

func (d *Documents) tableSaveVersion(ctx context.Context, call *session.ServerCall) (any, error) {
	s, err := structIn(call, 5)
	if err != nil {
		return nil, err
	}
	id, err := docID(s[0])
	if err != nil {
		return nil, err
	}
	kind, _ := s[1].(string)
	name, _ := s[2].(string)
	state, _ := s[3].([]byte)
	by, _ := s[4].(string)
	if kind == VersionNamed {
		return nil, session.Errorf(status.InvalidArgument, "the replica saves auto and restore versions only")
	}
	_, err = d.AddVersion(ctx, id, kind, name, state, by)
	return nil, tableErr(err)
}

func (d *Documents) tableLastVersion(ctx context.Context, call *session.ServerCall) (any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	id, err := docID(in)
	if err != nil {
		return nil, err
	}
	at, err := d.LastVersionAt(ctx, id)
	if err != nil {
		return nil, tableErr(err)
	}
	if at.IsZero() {
		return uint64(0), nil
	}
	return uint64(at.UnixMilli()), nil
}

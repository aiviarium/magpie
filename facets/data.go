package facets

import (
	"context"
	"errors"
	"maps"
	"strconv"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/data"
	"github.com/aiviarium/rookery/platform/internal/codes"
)

// rookery.data: the collections plugins declare (platform/data), read and
// written as the call's actor. Rows of a space follow the caller's level
// on space://<hex>, rows of a person are that person's, global rows follow
// the grants on plugin://<id> and on each row. A plugin reaches its own
// collections only; Rookery's own are not written here. The Sql service
// is rawsql's (sql.go), merged in when Deps.SQL is set.
type dataFacet struct{ base }

func init() { register("rookery.data", buildData) }

func buildData(d Deps) (*node.Facet, error) {
	if d.Data == nil {
		return nil, nil
	}
	f := &dataFacet{newBase(d, interfaces.Data, "rookery.data")}
	hs := map[string]handler{
		"Rows.find":        f.find,
		"Rows.count":       f.count,
		"Rows.aggregate":   f.aggregate,
		"Rows.get":         f.get,
		"Rows.insert":      f.insert,
		"Rows.update":      f.update,
		"Rows.upsert":      f.upsert,
		"Rows.delete":      f.delete,
		"Rows.restore":     f.restore,
		"Rows.batch":       f.batch,
		"Rows.import":      f.importRows,
		"Rows.history":     f.history,
		"Rows.collections": f.collections,
		"Live.live":        f.live,
		"Live.changes":     f.changes,
	}
	maps.Copy(hs, f.sqlHandlers())
	return f.bind(interfaces.Data, "rookery.data", hs)
}

// ---- values in

func (f *dataFacet) refIn(v any) (data.Ref, error) {
	m, err := f.t.Fields("CollectionRef", v)
	if err != nil {
		return data.Ref{}, invalid("%v", err)
	}
	r := data.Ref{Namespace: sval.String(m, "namespace"), Name: sval.String(m, "name")}
	if r.Namespace == "" || r.Name == "" {
		return r, invalid("a collection has a namespace and a name")
	}
	return r, nil
}

func idsIn(l []any) ([][16]byte, error) {
	out := make([][16]byte, 0, len(l))
	for _, x := range l {
		id, ok := uuidIn(x)
		if !ok {
			return nil, invalid("an id is a UUID")
		}
		out = append(out, id)
	}
	return out, nil
}

func optID(v any) (*[16]byte, error) {
	if v == nil {
		return nil, nil
	}
	id, ok := uuidIn(v)
	if !ok {
		return nil, invalid("an id is a UUID")
	}
	return &id, nil
}

// filterValue is a value as the filter reads it.
func filterValue(v api.Value) any {
	switch x := v.(type) {
	case api.UUID:
		return [16]byte(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = filterValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = filterValue(e)
		}
		return out
	}
	return v
}

// whereIn is a Where in the filter's JSON shape (FILTER.md).
func (f *dataFacet) whereIn(v any, depth int) (any, error) {
	if depth > 32 {
		return nil, invalid("a filter nests at most 32 deep")
	}
	name, x := f.t.Variant("Where", v)
	switch name {
	case "and", "or":
		l, _ := x.([]any)
		out := make([]any, len(l))
		for i, e := range l {
			w, err := f.whereIn(e, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = w
		}
		return map[string]any{name: out}, nil
	case "not":
		w, err := f.whereIn(x, depth+1)
		if err != nil {
			return nil, err
		}
		return map[string]any{"not": w}, nil
	case "field":
		m, err := f.t.Fields("FieldCondition", x)
		if err != nil {
			return nil, invalid("%v", err)
		}
		cond, err := f.t.Fields("Condition", m["condition"])
		if err != nil {
			return nil, invalid("%v", err)
		}
		ops := map[string]any{}
		for op, raw := range cond {
			switch op {
			case "in", "nin", "contains":
				l, _ := raw.([]any)
				vs := make([]any, len(l))
				for i, e := range l {
					v, err := f.valueIn(e)
					if err != nil {
						return nil, err
					}
					vs[i] = filterValue(v)
				}
				ops[op] = vs
			default:
				v, err := f.valueIn(raw)
				if err != nil {
					return nil, err
				}
				ops[op] = filterValue(v)
			}
		}
		return map[string]any{sval.String(m, "field"): ops}, nil
	}
	return nil, invalid("a filter of a kind this side does not know")
}

func (f *dataFacet) ordersIn(l []any) ([]data.Order, error) {
	out := make([]data.Order, 0, len(l))
	for _, x := range l {
		m, err := f.t.Fields("Order", x)
		if err != nil {
			return nil, invalid("%v", err)
		}
		out = append(out, data.Order{Field: sval.String(m, "field"), Descending: m["descending"] == true})
	}
	return out, nil
}

// queryIn reads a Query, or the like of a CountQuery or an Aggregate.
func (f *dataFacet) queryIn(m map[string]any) (data.Query, error) {
	var q data.Query
	var err error
	if q.Collection, err = f.refIn(m["collection"]); err != nil {
		return q, err
	}
	if q.Spaces, err = idsIn(sval.List(m, "spaces")); err != nil {
		return q, err
	}
	if w, ok := m["where"]; ok && w != nil {
		if q.Where, err = f.whereIn(w, 0); err != nil {
			return q, err
		}
	}
	if q.OrderBy, err = f.ordersIn(sval.List(m, "orderBy")); err != nil {
		return q, err
	}
	q.Search = sval.String(m, "search")
	q.Select = strings_(sval.List(m, "select"))
	q.Include = strings_(sval.List(m, "include"))
	q.Trashed = m["trashed"] == true
	q.Limit = int(min(sval.Uint(m, "limit"), data.MaxLimit))
	q.After = cursorIn(m["after"])
	return q, nil
}

func (f *dataFacet) optRev(m map[string]any) *uint64 {
	if v, ok := m["ifRev"].(uint64); ok {
		return &v
	}
	return nil
}

// ---- values out

func (f *dataFacet) rowOut(r data.Row) value.Struct {
	m := map[string]any{"id": value.UUID(r.ID), "rev": r.Rev, "createdAt": r.CreatedAt, "createdBy": r.CreatedBy,
		"updatedAt": optTime(r.UpdatedAt), "updatedBy": opt(r.UpdatedBy), "deletedAt": optTime(r.DeletedAt),
		"values": f.valuesOut(r.Values)}
	if r.Space != nil {
		m["space"] = value.UUID(*r.Space)
	}
	if r.User != nil {
		m["user"] = value.UUID(*r.User)
	}
	if r.Seq > 0 {
		m["seq"] = r.Seq
	}
	return f.mustStruct("Row", m)
}

func (f *dataFacet) refOut(r data.Ref) value.Struct {
	return f.mustStruct("CollectionRef", map[string]any{"namespace": r.Namespace, "name": r.Name})
}

func (f *dataFacet) pageOut(p data.Page) value.Struct {
	rows := make([]any, len(p.Rows))
	for i, r := range p.Rows {
		rows[i] = f.rowOut(r)
	}
	inc := make([]any, len(p.Included))
	for i, x := range p.Included {
		inc[i] = f.mustStruct("IncludedRow", map[string]any{"collection": f.refOut(x.Collection), "row": f.rowOut(x.Row)})
	}
	return f.mustStruct("RowPage", map[string]any{"rows": rows, "included": inc, "next": cursorOut(p.Next)})
}

// dataErr gives a failed op of a batch its path, ops/<index>.
func (f *dataFacet) dataErr(err error) error {
	var oe *data.OpError
	if errors.As(err, &oe) && codes.Of(err) == status.InvalidArgument {
		return f.t.Invalid([]string{"ops", strconv.Itoa(oe.Index)}, err.Error())
	}
	return err
}

// ---- Rows

func (f *dataFacet) find(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "Query")
	if err != nil {
		return nil, err
	}
	q, err := f.queryIn(in)
	if err != nil {
		return nil, err
	}
	p, err := f.d.Data.Find(ctx, c.Actor, q)
	if err != nil {
		return nil, err
	}
	return f.pageOut(p), nil
}

func (f *dataFacet) count(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CountQuery")
	if err != nil {
		return nil, err
	}
	q, err := f.queryIn(in)
	if err != nil {
		return nil, err
	}
	return f.d.Data.Count(ctx, c.Actor, q)
}

func (f *dataFacet) aggregate(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "Aggregate")
	if err != nil {
		return nil, err
	}
	q, err := f.queryIn(in)
	if err != nil {
		return nil, err
	}
	a := data.Aggregate{Collection: q.Collection, Spaces: q.Spaces, Where: q.Where, GroupBy: strings_(sval.List(in, "groupBy")),
		OrderBy: q.OrderBy, Limit: int(min(sval.Uint(in, "limit"), data.MaxLimit))}
	for _, x := range sval.List(in, "measures") {
		m, err := f.t.Fields("Measure", x)
		if err != nil {
			return nil, invalid("%v", err)
		}
		a.Measures = append(a.Measures, data.Measure{Op: f.t.EnumName(m["op"]), Field: sval.String(m, "field"), As: sval.String(m, "as")})
	}
	gs, err := f.d.Data.Aggregate(ctx, c.Actor, a)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(gs))
	for i, g := range gs {
		out[i] = f.mustStruct("AggregateRow", map[string]any{"group": f.valuesOut(g.Group), "values": f.valuesOut(g.Values)})
	}
	return out, nil
}

func (f *dataFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "GetRows")
	if err != nil {
		return nil, err
	}
	ref, err := f.refIn(in["collection"])
	if err != nil {
		return nil, err
	}
	ids, err := idsIn(sval.List(in, "ids"))
	if err != nil {
		return nil, err
	}
	rs, err := f.d.Data.Get(ctx, c.Actor, ref, ids, in["trashed"] == true)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(rs))
	for i, r := range rs {
		out[i] = f.rowOut(r)
	}
	return out, nil
}

func (f *dataFacet) insertIn(v any) (data.Insert, string, error) {
	m, err := f.t.Fields("Insert", v)
	if err != nil {
		return data.Insert{}, "", invalid("%v", err)
	}
	var in data.Insert
	if in.Collection, err = f.refIn(m["collection"]); err != nil {
		return in, "", err
	}
	if in.Space, err = optID(m["space"]); err != nil {
		return in, "", err
	}
	if in.Values, err = f.valuesIn(m["values"]); err != nil {
		return in, "", err
	}
	return in, sval.String(m, "idempotencyKey"), nil
}

func (f *dataFacet) updateIn(v any) (data.Update, string, error) {
	m, err := f.t.Fields("Update", v)
	if err != nil {
		return data.Update{}, "", invalid("%v", err)
	}
	var u data.Update
	if u.Collection, err = f.refIn(m["collection"]); err != nil {
		return u, "", err
	}
	id, ok := uuidIn(m["id"])
	if !ok {
		return u, "", invalid("a row's id is a UUID")
	}
	u.ID = id
	if u.Patch, err = f.valuesIn(m["patch"]); err != nil {
		return u, "", err
	}
	for _, x := range sval.List(m, "ops") {
		o, err := f.t.Fields("FieldOp", x)
		if err != nil {
			return u, "", invalid("%v", err)
		}
		val, err := f.valueIn(o["value"])
		if o["value"] == nil {
			val, err = nil, nil
		}
		if err != nil {
			return u, "", err
		}
		u.Ops = append(u.Ops, data.FieldOp{Field: sval.String(o, "field"), Op: f.t.EnumName(o["op"]), Value: val})
	}
	u.IfRev = f.optRev(m)
	return u, sval.String(m, "idempotencyKey"), nil
}

func (f *dataFacet) upsertIn(v any) (data.Upsert, error) {
	m, err := f.t.Fields("Upsert", v)
	if err != nil {
		return data.Upsert{}, invalid("%v", err)
	}
	var u data.Upsert
	if u.Collection, err = f.refIn(m["collection"]); err != nil {
		return u, err
	}
	if u.Space, err = optID(m["space"]); err != nil {
		return u, err
	}
	u.On = strings_(sval.List(m, "on"))
	u.Values, err = f.valuesIn(m["values"])
	return u, err
}

func (f *dataFacet) deleteIn(v any) (data.Delete, error) {
	m, err := f.t.Fields("Delete", v)
	if err != nil {
		return data.Delete{}, invalid("%v", err)
	}
	var d data.Delete
	if d.Collection, err = f.refIn(m["collection"]); err != nil {
		return d, err
	}
	id, ok := uuidIn(m["id"])
	if !ok {
		return d, invalid("a row's id is a UUID")
	}
	d.ID, d.Purge, d.IfRev = id, m["purge"] == true, f.optRev(m)
	return d, nil
}

func (f *dataFacet) restoreIn(v any) (data.Restore, error) {
	m, err := f.t.Fields("Restore", v)
	if err != nil {
		return data.Restore{}, invalid("%v", err)
	}
	var r data.Restore
	if r.Collection, err = f.refIn(m["collection"]); err != nil {
		return r, err
	}
	id, ok := uuidIn(m["id"])
	if !ok {
		return r, invalid("a row's id is a UUID")
	}
	r.ID = id
	return r, nil
}

func (f *dataFacet) insert(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	v, err := call.Input()
	if err != nil {
		return nil, err
	}
	in, key, err := f.insertIn(v)
	if err != nil {
		return nil, err
	}
	r, err := f.d.Data.Insert(ctx, c.Actor, in, key)
	if err != nil {
		return nil, err
	}
	return f.rowOut(r), nil
}

func (f *dataFacet) update(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	v, err := call.Input()
	if err != nil {
		return nil, err
	}
	u, key, err := f.updateIn(v)
	if err != nil {
		return nil, err
	}
	r, err := f.d.Data.Update(ctx, c.Actor, u, key)
	if err != nil {
		return nil, err
	}
	return f.rowOut(r), nil
}

func (f *dataFacet) upsert(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	v, err := call.Input()
	if err != nil {
		return nil, err
	}
	u, err := f.upsertIn(v)
	if err != nil {
		return nil, err
	}
	r, err := f.d.Data.Upsert(ctx, c.Actor, u, "")
	if err != nil {
		return nil, err
	}
	return f.rowOut(r), nil
}

func (f *dataFacet) delete(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	v, err := call.Input()
	if err != nil {
		return nil, err
	}
	d, err := f.deleteIn(v)
	if err != nil {
		return nil, err
	}
	r, err := f.d.Data.Delete(ctx, c.Actor, d)
	if err != nil {
		return nil, err
	}
	return f.rowOut(r), nil
}

func (f *dataFacet) restore(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	v, err := call.Input()
	if err != nil {
		return nil, err
	}
	r, err := f.restoreIn(v)
	if err != nil {
		return nil, err
	}
	row, err := f.d.Data.Restore(ctx, c.Actor, r)
	if err != nil {
		return nil, err
	}
	return f.rowOut(row), nil
}

func (f *dataFacet) batch(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "Batch")
	if err != nil {
		return nil, err
	}
	l := sval.List(in, "ops")
	if len(l) == 0 || len(l) > data.MaxBatch {
		return nil, invalid("a batch has 1 to %d ops", data.MaxBatch)
	}
	ops := make([]data.Op, len(l))
	kinds := make([]string, len(l))
	at := func(i int, err error) error {
		if err == nil {
			return nil
		}
		return f.dataErr(&data.OpError{Index: i, Err: err})
	}
	for i, x := range l {
		name, v := f.t.Variant("Op", x)
		switch name {
		case "insert":
			in, _, err := f.insertIn(v)
			if err != nil {
				return nil, at(i, err)
			}
			ops[i].Insert = &in
		case "update":
			u, _, err := f.updateIn(v)
			if err != nil {
				return nil, at(i, err)
			}
			ops[i].Update = &u
		case "upsert":
			u, err := f.upsertIn(v)
			if err != nil {
				return nil, at(i, err)
			}
			ops[i].Upsert = &u
		case "delete":
			d, err := f.deleteIn(v)
			if err != nil {
				return nil, at(i, err)
			}
			ops[i].Delete = &d
		case "restore":
			r, err := f.restoreIn(v)
			if err != nil {
				return nil, at(i, err)
			}
			ops[i].Restore = &r
		case "publish":
			m, err := f.t.Fields("TopicPublish", v)
			if err != nil {
				return nil, at(i, invalid("%v", err))
			}
			topic := sval.String(m, "topic")
			if err := c.own("topic", topic); err != nil {
				return nil, at(i, err)
			}
			p, err := f.valueIn(m["payload"])
			if err != nil {
				return nil, at(i, err)
			}
			ops[i].Publish = &data.Publish{Topic: topic, Payload: p}
		case "enqueue":
			m, err := f.t.Fields("JobEnqueue", v)
			if err != nil {
				return nil, at(i, invalid("%v", err))
			}
			kind := sval.String(m, "kind")
			if err := c.own("job kind", kind); err != nil {
				return nil, at(i, err)
			}
			params, err := f.valuesIn(m["params"])
			if err != nil {
				return nil, at(i, err)
			}
			kinds[i] = kind
			ops[i].Enqueue = &data.Enqueue{Kind: kind, Params: params, Subject: sval.String(m, "subject")}
		default:
			return nil, at(i, invalid("an op of a kind this side does not know"))
		}
	}
	rs, err := f.d.Data.Batch(ctx, c.Actor, ops, sval.String(in, "idempotencyKey"))
	if err != nil {
		return nil, f.dataErr(err)
	}
	out := make([]any, len(rs))
	for i, r := range rs {
		switch {
		case r.Row != nil:
			out[i] = f.t.MustUnion("OpResult", "row", f.rowOut(*r.Row))
		case r.Job != nil:
			ref := map[string]any{"id": value.UUID(*r.Job), "kind": kinds[i]}
			if ops[i].Enqueue != nil {
				ref["subject"] = opt(ops[i].Enqueue.Subject)
			}
			out[i] = f.t.MustUnion("OpResult", "job", f.mustStruct("JobRef", ref))
		default:
			out[i] = f.t.MustUnion("OpResult", "published", r.Published)
		}
	}
	return out, nil
}

func (f *dataFacet) importRows(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "Import")
	if err != nil {
		return nil, err
	}
	var im data.Import
	if im.Collection, err = f.refIn(in["collection"]); err != nil {
		return nil, err
	}
	if im.Space, err = optID(in["space"]); err != nil {
		return nil, err
	}
	for _, x := range sval.List(in, "rows") {
		vs, err := f.valuesIn(x)
		if err != nil {
			return nil, err
		}
		im.Rows = append(im.Rows, vs)
	}
	im.Upsert = f.t.EnumName(in["mode"]) == "upsert"
	im.On = strings_(sval.List(in, "on"))
	res, err := f.d.Data.Import(ctx, c.Actor, im)
	if err != nil {
		return nil, err
	}
	failed := make([]any, len(res.Failed))
	for i, x := range res.Failed {
		failed[i] = f.mustStruct("ImportFailure", map[string]any{"index": uint64(x.Index), "failure": f.failureOut(codes.Failure(x.Err))})
	}
	return f.mustStruct("ImportResult", map[string]any{"inserted": uint64(res.Inserted), "updated": uint64(res.Updated), "failed": failed}), nil
}

func (f *dataFacet) history(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "HistoryRequest")
	if err != nil {
		return nil, err
	}
	ref, err := f.refIn(in["collection"])
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in["id"])
	if !ok {
		return nil, invalid("a row's id is a UUID")
	}
	es, next, err := f.d.Data.History(ctx, c.Actor, ref, id, int(min(sval.Uint(in, "limit"), data.MaxLimit)), cursorIn(in["after"]))
	if err != nil {
		return nil, err
	}
	out := make([]any, len(es))
	for i, e := range es {
		chs := map[string]any{}
		for k, ch := range e.Changes {
			m := map[string]any{}
			if ch.HasBefore {
				m["before"] = f.valueOut(ch.Before)
			}
			if ch.HasAfter {
				m["after"] = f.valueOut(ch.After)
			}
			chs[k] = f.mustStruct("Change", m)
		}
		out[i] = f.mustStruct("HistoryEntry", map[string]any{"rev": e.Rev, "at": e.At, "by": e.By, "changes": chs})
	}
	return f.mustStruct("HistoryPage", map[string]any{"entries": out, "next": cursorOut(next)}), nil
}

func (f *dataFacet) collections(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CollectionsQuery")
	if err != nil {
		return nil, err
	}
	ns := sval.String(in, "namespace")
	if c.Plugin != "" {
		if ns != "" && ns != c.Plugin {
			return []any{}, nil
		}
		ns = c.Plugin
	}
	cs, err := f.d.Data.Collections(ctx, ns)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, x := range cs {
		info := x.Info()
		ownSelf := c.Plugin == x.Plugin && c.Principal == ""
		if info.AdminOnly && !c.admin && !ownSelf {
			continue
		}
		fields := make([]any, len(info.Fields))
		for i, fd := range info.Fields {
			fields[i] = f.mustStruct("FieldInfo", map[string]any{"name": fd.Name, "type": fd.Type, "required": fd.Required,
				"refTo": opt(fd.RefTo), "values": toAnyStrings(fd.Values)})
		}
		kind := "table"
		if info.Log {
			kind = "log"
		}
		out = append(out, f.mustStruct("CollectionInfo", map[string]any{
			"collection": f.refOut(data.Ref{Namespace: x.Plugin, Name: x.Def.Name}),
			"kind":       f.t.Enum("CollectionKind." + kind), "scope": f.t.Enum("CollectionScope." + string(info.Scope)),
			"fields": fields, "trash": info.Trash, "searchFields": toAnyStrings(info.SearchFields)}))
	}
	return out, nil
}

func toAnyStrings(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// ---- Live

func (f *dataFacet) live(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "Query")
	if err != nil {
		return nil, err
	}
	q, err := f.queryIn(in)
	if err != nil {
		return nil, err
	}
	err = f.d.Data.Live(ctx, c.Actor, q, func(ev data.LiveEvent) error {
		var out value.Union
		switch {
		case ev.Page != nil:
			out = f.t.MustUnion("LiveEvent", "page", f.pageOut(*ev.Page))
		case ev.Change != nil:
			m := map[string]any{"op": f.t.Enum("LiveOp." + ev.Change.Op), "id": value.UUID(ev.Change.ID)}
			if ev.Change.Row != nil {
				m["row"] = f.rowOut(*ev.Change.Row)
			}
			out = f.t.MustUnion("LiveEvent", "change", f.mustStruct("RowChange", m))
		default:
			out = f.t.MustUnion("LiveEvent", "reset", f.mustStruct("Precondition",
				map[string]any{"reason": "data.live.reset", "message": ev.Reset.Error()}))
		}
		return call.Send(ctx, out)
	})
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil, nil
	}
	return nil, err
}

func (f *dataFacet) changes(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "FeedRequest")
	if err != nil {
		return nil, err
	}
	var refs []data.Ref
	for _, x := range sval.List(in, "collections") {
		r, err := f.refIn(x)
		if err != nil {
			return nil, err
		}
		refs = append(refs, r)
	}
	var after *uint64
	if v, ok := in["after"].(uint64); ok {
		after = &v
	}
	err = f.d.Data.Changes(ctx, c.Actor, refs, after, func(e data.FeedEvent) error {
		m := map[string]any{"seq": e.Seq, "collection": f.refOut(e.Collection), "op": f.t.Enum("ChangeOp." + e.Op),
			"id": value.UUID(e.ID), "at": e.At, "by": e.By}
		if e.Space != nil {
			m["space"] = value.UUID(*e.Space)
		}
		if e.Row != nil {
			m["row"] = f.rowOut(*e.Row)
		}
		return call.Send(ctx, f.mustStruct("FeedEvent", m))
	})
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil, nil
	}
	return nil, err
}

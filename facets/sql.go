package facets

import (
	"context"
	"errors"
	"io"

	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/rawsql"
)

// The Sql service of rookery.data: raw SQL as the calling plugin's own
// database role, in its own schema and over the views of its collections
// (platform/rawsql). Only a plugin calls query, execute, stream and
// transact, for itself; credential and rotateCredential take manage, an
// administrator's.
//
// rookery.data is DATA's facet. Its builder merges these handlers, made
// with its own base so the types are rookery.data's:
//
//	maps.Copy(handlers, f.base.sqlHandlers())
//
// which adds nothing while Deps.SQL is nil.
type sqlService struct{ base }

func (b base) sqlHandlers() map[string]handler {
	if b.d.SQL == nil {
		return nil
	}
	s := sqlService{b}
	return map[string]handler{
		"Sql.query":            s.query,
		"Sql.execute":          s.execute,
		"Sql.stream":           s.stream,
		"Sql.transact":         s.transact,
		"Sql.credential":       s.credential,
		"Sql.rotateCredential": s.rotateCredential,
	}
}

// plugin is the plugin whose role a call runs as.
func (c caller) sqlPlugin() (string, error) {
	if c.Plugin == "" {
		return "", session.Errorf(status.PermissionDenied, "raw SQL runs as a plugin's role; %s is no plugin", c.Principal)
	}
	return c.Plugin, nil
}

func (s sqlService) statementIn(v any) (string, []api.Value, error) {
	m, err := s.t.Fields("SqlStatement", v)
	if err != nil {
		return "", nil, err
	}
	l := sval.List(m, "params")
	ps := make([]api.Value, len(l))
	for i, x := range l {
		if ps[i], err = s.valueIn(x); err != nil {
			return "", nil, err
		}
	}
	return sval.String(m, "sql"), ps, nil
}

func (s sqlService) rowOut(r []api.Value) []any {
	out := make([]any, len(r))
	for i, x := range r {
		out[i] = s.valueOut(x)
	}
	return out
}

func (s sqlService) rowsOut(r rawsql.Rows) value.Struct {
	cols := make([]any, len(r.Columns))
	for i, c := range r.Columns {
		cols[i] = c
	}
	rows := make([]any, len(r.Rows))
	for i, x := range r.Rows {
		rows[i] = s.rowOut(x)
	}
	return s.mustStruct("SqlRows", map[string]any{"columns": cols, "rows": rows, "truncated": r.Truncated})
}

func (s sqlService) query(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	p, err := c.sqlPlugin()
	if err != nil {
		return nil, err
	}
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	q, ps, err := s.statementIn(in)
	if err != nil {
		return nil, err
	}
	r, err := s.d.SQL.Query(ctx, p, q, ps)
	if err != nil {
		return nil, err
	}
	return s.rowsOut(r), nil
}

func (s sqlService) execute(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	p, err := c.sqlPlugin()
	if err != nil {
		return nil, err
	}
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	q, ps, err := s.statementIn(in)
	if err != nil {
		return nil, err
	}
	return s.d.SQL.Execute(ctx, p, q, ps)
}

func (s sqlService) stream(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	p, err := c.sqlPlugin()
	if err != nil {
		return nil, err
	}
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	q, ps, err := s.statementIn(in)
	if err != nil {
		return nil, err
	}
	return nil, s.d.SQL.Stream(ctx, p, q, ps, func(cols []string) error {
		l := make([]any, len(cols))
		for i, c := range cols {
			l[i] = c
		}
		return call.Send(ctx, s.t.MustUnion("SqlItem", "columns", l))
	}, func(r []api.Value) error {
		return call.Send(ctx, s.t.MustUnion("SqlItem", "row", s.rowOut(r)))
	})
}

// transact runs a transaction as one call: a begin step first, then
// statements and messages, each answered in order, then commit. Input that
// ends without commit, a failed step, cancelling, or the transaction's
// time limits roll it back.
func (s sqlService) transact(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	p, err := c.sqlPlugin()
	if err != nil {
		return nil, err
	}
	first, err := call.Recv(ctx)
	if errors.Is(err, io.EOF) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	name, x := s.t.Variant("TxStep", first)
	if name != "begin" {
		return nil, invalid("a transaction starts with begin")
	}
	var lease *rawsql.LeaseFence
	if m, err := s.t.Fields("TxBegin", x); err == nil && m["lease"] != nil {
		l, err := s.t.Fields("LeaseFence", m["lease"])
		if err != nil {
			return nil, err
		}
		n := sval.String(l, "name")
		if err := c.own("lease", n); err != nil {
			return nil, err
		}
		lease = &rawsql.LeaseFence{Name: n, Fence: sval.Uint(l, "fence")}
	}
	tx, err := s.d.SQL.Begin(ctx, p, c.principal(), lease)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result := func(variant string, v any) error { return call.Send(ctx, s.t.MustUnion("TxResult", variant, v)) }
	if err := result("begun", nil); err != nil {
		return nil, err
	}
	for {
		step, err := call.Recv(ctx)
		if errors.Is(err, io.EOF) {
			return nil, nil // ended without commit: rolled back
		}
		if err != nil {
			return nil, err
		}
		name, x := s.t.Variant("TxStep", step)
		switch name {
		case "query", "execute":
			q, ps, err := s.statementIn(x)
			if err != nil {
				return nil, err
			}
			if name == "query" {
				r, err := tx.Query(ctx, q, ps)
				if err != nil {
					return nil, err
				}
				err = result("rows", s.rowsOut(r))
				if err != nil {
					return nil, err
				}
				continue
			}
			n, err := tx.Execute(ctx, q, ps)
			if err != nil {
				return nil, err
			}
			if err := result("affected", n); err != nil {
				return nil, err
			}
		case "publish":
			m, err := s.t.Fields("TopicPublish", x)
			if err != nil {
				return nil, err
			}
			topic := sval.String(m, "topic")
			if err := c.own("topic", topic); err != nil {
				return nil, err
			}
			payload, err := s.valueIn(m["payload"])
			if err != nil {
				return nil, err
			}
			if err := tx.Publish(rawsql.Message{Topic: topic, Payload: payload}); err != nil {
				return nil, err
			}
			if err := result("published", nil); err != nil {
				return nil, err
			}
		case "commit":
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			return nil, result("committed", nil)
		case "begin":
			return nil, invalid("the transaction has begun already")
		default:
			return nil, invalid("a step of a kind this side does not know")
		}
	}
}

func (s sqlService) pluginIn(call *session.ServerCall, c caller) (string, error) {
	if !c.admin {
		return "", session.Errorf(status.PermissionDenied, "a plugin's database credential is an administrator's")
	}
	in, err := call.Input()
	if err != nil {
		return "", err
	}
	p, _ := in.(string)
	if err := rawsql.CheckPlugin(p); err != nil {
		return "", invalid("%q is no plugin id", p)
	}
	return p, nil
}

func (s sqlService) credentialOut(ctx context.Context, p string) (any, error) {
	url, role, err := s.d.SQL.Credential(ctx, p)
	if err != nil {
		return nil, err
	}
	return s.mustStruct("SqlCredential", map[string]any{"url": url, "role": role}), nil
}

func (s sqlService) credential(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	p, err := s.pluginIn(call, c)
	if err != nil {
		return nil, err
	}
	out, err := s.credentialOut(ctx, p)
	s.audit(ctx, c, "rookery.sql.credential", "plugin:"+p, nil, err)
	return out, err
}

func (s sqlService) rotateCredential(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	p, err := s.pluginIn(call, c)
	if err != nil {
		return nil, err
	}
	if err := s.d.SQL.Rotate(ctx, p); err != nil {
		s.audit(ctx, c, "rookery.sql.rotate", "plugin:"+p, nil, err)
		return nil, err
	}
	out, err := s.credentialOut(ctx, p)
	s.audit(ctx, c, "rookery.sql.rotate", "plugin:"+p, nil, err)
	return out, err
}

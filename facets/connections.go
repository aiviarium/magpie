package facets

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/connections"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// rookery.connections: a caller sees the global connections, their own,
// and a space's they hold view on. Changing one: a global one needs an
// administrator, a space's manage on the space, a person's own that
// person. A plugin's host half sees only the types it declares, and
// Credentials.resolve gives one with its secrets only to the plugin that
// declares its type, as the person the call serves may reach it.
type connectionsFacet struct{ base }

func init() { register("rookery.connections", buildConnections) }

func buildConnections(d Deps) (*node.Facet, error) {
	if d.Connections == nil {
		return nil, nil
	}
	f := &connectionsFacet{newBase(d, interfaces.Connections, "rookery.connections")}
	return f.bind(interfaces.Connections, "rookery.connections", map[string]handler{
		"Connections.types":   f.types,
		"Connections.list":    f.list,
		"Connections.get":     f.get,
		"Connections.create":  f.create,
		"Connections.update":  f.update,
		"Connections.remove":  f.remove,
		"Connections.test":    f.test,
		"Credentials.resolve": f.resolve,
	})
}

func connResource(id [16]byte) string { return "connection://" + ids.Hex(id) }

// problem turns a connections.Problem into an invalid_argument with its
// path.
func (f *connectionsFacet) problem(err error) error {
	var p *connections.Problem
	if errors.As(err, &p) {
		return f.t.Invalid(p.Path, p.Message)
	}
	return err
}

func (f *connectionsFacet) typeOut(t connections.Type) value.Struct {
	secrets := make([]any, len(t.Secrets))
	for i, s := range t.Secrets {
		secrets[i] = f.mustStruct("SecretField", map[string]any{"name": s.Name, "required": s.Required, "label": opt(s.Label)})
	}
	scopes := make([]any, len(t.Scopes))
	for i, s := range t.Scopes {
		scopes[i] = f.t.Enum("ConnectionScope." + string(s))
	}
	return f.mustStruct("ConnectionType", map[string]any{"id": t.ID, "label": t.Label, "plugin": opt(t.Plugin),
		"config": f.valueOut(map[string]any(t.Config)), "secrets": secrets, "scopes": scopes, "testable": t.Testable})
}

func (f *connectionsFacet) out(ctx context.Context, c connections.Connection) (value.Struct, error) {
	m := map[string]any{"id": value.UUID(c.ID), "type": c.Type, "name": c.Name, "scope": f.t.Enum("ConnectionScope." + string(c.Scope)),
		"config": f.valuesOut(c.Config), "secrets": anyStrings(c.Secrets), "createdBy": c.CreatedBy, "updatedAt": c.UpdatedAt}
	if c.Space != nil {
		m["space"] = value.UUID(*c.Space)
	}
	if strings.HasPrefix(c.Owner, "user:") {
		u, err := f.d.Platform.Users().GetByPrincipal(ctx, c.Owner)
		if err == nil {
			m["owner"] = value.UUID(u.ID)
		} else if !errors.Is(err, api.ErrNotFound) {
			return nil, err
		}
	}
	return f.mustStruct("Connection", m), nil
}

func anyStrings(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// pluginTypes are the types a plugin's host half declares, nil for any
// other caller.
func (f *connectionsFacet) pluginTypes(ctx context.Context, c caller) ([]string, error) {
	if c.Plugin == "" {
		return nil, nil
	}
	ts, err := f.d.Connections.Types(ctx)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, t := range ts {
		if t.Plugin == c.Plugin {
			out = append(out, t.ID)
		}
	}
	return out, nil
}

func (f *connectionsFacet) typeDenied(c caller, typ string) error {
	return session.Errorf(status.PermissionDenied, "the plugin %s reaches only the connection types it declares, not %s", c.Plugin, typ)
}

// reaches reports whether the caller (or the person a plugin serves)
// reaches a connection at a level: global ones at view, their own, and a
// space's by their level on the space.
func (f *connectionsFacet) reaches(ctx context.Context, c caller, conn connections.Connection, l api.Level) (bool, error) {
	switch conn.Scope {
	case connections.ScopeGlobal:
		return l <= api.LevelView || c.admin, nil
	case connections.ScopeUser:
		return conn.Owner != "" && conn.Owner == c.ownPrincipal(), nil
	case connections.ScopeSpace:
		have, err := f.level(ctx, c, SpaceURI(*conn.Space))
		return have >= l, err
	}
	return false, nil
}

// visible returns a connection the caller may view, else not_found.
func (f *connectionsFacet) visible(ctx context.Context, c caller, id [16]byte) (connections.Connection, error) {
	conn, err := f.d.Connections.Get(ctx, id)
	if err != nil {
		return conn, err
	}
	ok, err := f.reaches(ctx, c, conn, api.LevelView)
	if err != nil {
		return conn, err
	}
	if ok && c.Plugin != "" {
		ts, err := f.pluginTypes(ctx, c)
		if err != nil {
			return conn, err
		}
		ok = slices.Contains(ts, conn.Type)
	}
	if !ok {
		return conn, f.t.NotFound("connection", ids.Hex(id))
	}
	return conn, nil
}

// changeable returns a connection the caller may change.
func (f *connectionsFacet) changeable(ctx context.Context, c caller, id [16]byte) (connections.Connection, error) {
	conn, err := f.visible(ctx, c, id)
	if err != nil {
		return conn, err
	}
	ok, err := f.reaches(ctx, c, conn, api.LevelManage)
	if err != nil {
		return conn, err
	}
	if !ok {
		return conn, f.denied(connResource(id), api.LevelManage)
	}
	return conn, nil
}

func (f *connectionsFacet) types(ctx context.Context, _ *session.ServerCall, _ caller) (any, error) {
	ts, err := f.d.Connections.Types(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(ts))
	for i, t := range ts {
		out[i] = f.typeOut(t)
	}
	return out, nil
}

func (f *connectionsFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "ConnectionQuery")
	if err != nil {
		return nil, err
	}
	q := connections.Query{Type: sval.String(in, "type"), Owner: c.ownPrincipal()}
	if q.Types, err = f.pluginTypes(ctx, c); err != nil {
		return nil, err
	}
	if q.Type != "" && q.Types != nil && !slices.Contains(q.Types, q.Type) {
		return nil, f.typeDenied(c, q.Type)
	}
	if id, ok := uuidIn(in["space"]); ok {
		if err := f.need(ctx, c, SpaceURI(id), api.LevelView); err != nil {
			return nil, err
		}
		q.Spaces = [][16]byte{id}
	}
	cs, err := f.d.Connections.List(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(cs))
	for _, conn := range cs {
		o, err := f.out(ctx, conn)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

func (f *connectionsFacet) idIn(call *session.ServerCall) ([16]byte, error) {
	in, err := call.Input()
	if err != nil {
		return [16]byte{}, err
	}
	id, ok := uuidIn(in)
	if !ok {
		return id, invalid("a connection's id is a UUID")
	}
	return id, nil
}

func (f *connectionsFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	id, err := f.idIn(call)
	if err != nil {
		return nil, err
	}
	conn, err := f.visible(ctx, c, id)
	if err != nil {
		return nil, err
	}
	return f.out(ctx, conn)
}

func bytesMap(v any) map[string][]byte {
	out := map[string][]byte{}
	switch m := v.(type) {
	case map[string]any:
		for k, x := range m {
			b, _ := x.([]byte)
			out[k] = b
		}
	case cbor.Map:
		for _, p := range m {
			k, _ := p.Key.(string)
			b, _ := p.Value.([]byte)
			out[k] = b
		}
	}
	return out
}

func (f *connectionsFacet) create(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "CreateConnection")
	if err != nil {
		return nil, err
	}
	n := connections.New{Type: sval.String(in, "type"), Name: sval.String(in, "name"),
		Scope: connections.Scope(f.t.EnumName(in["scope"])), Secrets: bytesMap(in["secrets"]), By: c.by()}
	if n.Config, err = f.valuesIn(in["config"]); err != nil {
		return nil, err
	}
	if ts, err := f.pluginTypes(ctx, c); err != nil {
		return nil, err
	} else if ts != nil && !slices.Contains(ts, n.Type) {
		return nil, f.typeDenied(c, n.Type)
	}
	switch n.Scope {
	case connections.ScopeGlobal:
		if !c.admin {
			return nil, f.denied("connection://global", api.LevelManage)
		}
	case connections.ScopeSpace:
		id, ok := uuidIn(in["space"])
		if !ok {
			return nil, invalid("a space's connection names the space")
		}
		if err := f.need(ctx, c, SpaceURI(id), api.LevelManage); err != nil {
			return nil, err
		}
		n.Space = id
	case connections.ScopeUser:
		if n.Owner = c.ownPrincipal(); n.Owner == "" {
			return nil, invalid("the caller has no connections of its own; use global")
		}
	default:
		return nil, invalid("a connection's scope is global, space or user")
	}
	made, err := f.d.Connections.Create(ctx, n)
	if err != nil {
		return nil, f.problem(err)
	}
	f.audit(ctx, c, "connection.create", connResource(made.ID), api.Values{"type": made.Type, "name": made.Name}, nil)
	return f.out(ctx, made)
}

func (f *connectionsFacet) update(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "UpdateConnection")
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in["id"])
	if !ok {
		return nil, invalid("a connection's id is a UUID")
	}
	if _, err := f.changeable(ctx, c, id); err != nil {
		return nil, err
	}
	ch := connections.Change{Set: bytesMap(in["setSecrets"]), Clear: strings_(sval.List(in, "clearSecrets"))}
	if name, ok := in["name"].(string); ok {
		ch.Name = &name
	}
	if in["config"] != nil {
		if ch.Config, err = f.valuesIn(in["config"]); err != nil {
			return nil, err
		}
	}
	changed, err := f.d.Connections.Update(ctx, id, ch)
	if err != nil {
		return nil, f.problem(err)
	}
	f.audit(ctx, c, "connection.update", connResource(id),
		api.Values{"secretsSet": anyStrings(keys(ch.Set)), "secretsCleared": anyStrings(ch.Clear)}, nil)
	return f.out(ctx, changed)
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (f *connectionsFacet) remove(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	id, err := f.idIn(call)
	if err != nil {
		return nil, err
	}
	if _, err := f.changeable(ctx, c, id); err != nil {
		if errors.Is(err, api.ErrNotFound) || errCode(err) == status.NotFound {
			return nil, nil // already gone, or never the caller's to see
		}
		return nil, err
	}
	_, err = f.d.Connections.Remove(ctx, id)
	f.audit(ctx, c, "connection.remove", connResource(id), nil, err)
	return nil, err
}

func errCode(err error) status.Code {
	var se *session.Error
	if errors.As(err, &se) {
		return se.Code
	}
	return status.Unknown
}

func (f *connectionsFacet) test(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	id, err := f.idIn(call)
	if err != nil {
		return nil, err
	}
	conn, err := f.changeable(ctx, c, id)
	if err != nil {
		return nil, err
	}
	t, err := f.d.Connections.Test(ctx, conn)
	if errors.Is(err, connections.ErrNoTester) {
		return nil, session.Errorf(status.Unavailable, "the plugin that declares %s cannot test it now", conn.Type)
	}
	if err != nil {
		return nil, err
	}
	return f.mustStruct("ConnectionTested", map[string]any{"ok": t.OK, "message": t.Message, "status": opt(t.Status)}), nil
}

// resolve gives a connection with its secrets to the plugin that declares
// its type, as the person the call serves reaches it.
func (f *connectionsFacet) resolve(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if c.Plugin == "" {
		return nil, session.Errorf(status.PermissionDenied, "only a plugin's host half resolves credentials, for the types it declares")
	}
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	variant, v := f.t.Variant("ConnectionRef", in)
	var conn connections.Connection
	switch variant {
	case "id":
		id, ok := uuidIn(v)
		if !ok {
			return nil, invalid("a connection's id is a UUID")
		}
		if conn, err = f.visible(ctx, c, id); err != nil {
			return nil, err
		}
	case "named":
		m, err := f.t.Fields("NamedConnection", v)
		if err != nil {
			return nil, err
		}
		var space *[16]byte
		if id, ok := uuidIn(m["space"]); ok {
			if have, err := f.level(ctx, c, SpaceURI(id)); err != nil {
				return nil, err
			} else if have >= api.LevelView {
				space = &id
			}
		}
		typ, name := sval.String(m, "type"), sval.String(m, "name")
		conn, err = f.d.Connections.Find(ctx, typ, name, c.ownPrincipal(), space)
		if err != nil {
			return nil, err
		}
		if conn, err = f.visible(ctx, c, conn.ID); err != nil {
			return nil, err
		}
	default:
		return nil, invalid("a connection is named by id or by type and name")
	}
	t, err := f.d.Connections.Type(ctx, conn.Type)
	if err != nil {
		return nil, err
	}
	if t.Plugin != c.Plugin {
		return nil, f.typeDenied(c, conn.Type)
	}
	secrets, err := f.d.Connections.Secrets(ctx, conn.ID)
	if err != nil {
		return nil, err
	}
	o, err := f.out(ctx, conn)
	if err != nil {
		return nil, err
	}
	sm := make(map[string]any, len(secrets))
	for k, b := range secrets {
		sm[k] = b
	}
	f.audit(ctx, c, "connection.resolve", connResource(conn.ID), api.Values{"plugin": c.Plugin}, nil)
	return f.mustStruct("Credential", map[string]any{"connection": o, "secrets": sm}), nil
}

package facets

import (
	"context"
	"strings"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/settings"
)

// rookery.settings: settings resolve for the caller: their own value,
// the space's they name, the global one, the changed default, the
// declared default. Writes:
//
//   - default: the namespace's owner (the plugin, or node:<namespace>) or
//     an administrator;
//   - global: an administrator;
//   - space: those who manage the space;
//   - user: the caller, for themselves.
//
// A plugin's host half reads and writes its own namespace only.
type settingsFacet struct{ base }

func init() { register("rookery.settings", buildSettings) }

func buildSettings(d Deps) (*node.Facet, error) {
	if d.Settings == nil {
		return nil, nil
	}
	f := &settingsFacet{newBase(d, interfaces.Settings, "rookery.settings")}
	return f.bind(interfaces.Settings, "rookery.settings", map[string]handler{
		"Settings.get":   f.get,
		"Settings.list":  f.list,
		"Settings.set":   f.set,
		"Settings.reset": f.reset,
	})
}

// ownsNamespace reports whether the caller is a namespace's owner or an
// administrator.
func (c caller) ownsNamespace(ns string) bool {
	n := c.namespace()
	return n == "" || n == ns
}

// pluginNamespace refuses a plugin's host half another plugin's namespace.
func (c caller) pluginNamespace(ns string) error {
	if c.Plugin != "" && ns != c.Plugin {
		return session.Errorf(status.PermissionDenied, "the plugin %s reaches its own namespace, not %s", c.Plugin, ns)
	}
	return nil
}

// own is the principal whose own values the caller has, or "".
func (c caller) ownPrincipal() string {
	if strings.HasPrefix(c.Principal, "user:") || (strings.HasPrefix(c.Principal, "node:") && c.Plugin == "") {
		return c.Principal
	}
	return ""
}

// target is whom a read resolves for; a space needs view on it.
func (f *settingsFacet) target(ctx context.Context, c caller, in map[string]any) (settings.Target, error) {
	t := settings.Target{Principal: c.ownPrincipal()}
	if id, ok := uuidIn(in["space"]); ok {
		if err := f.need(ctx, c, SpaceURI(id), api.LevelView); err != nil {
			return t, err
		}
		t.Space = &id
	}
	return t, nil
}

var argumentKinds = map[string]string{"string": "text", "text": "longText", "secret": "secret", "number": "number",
	"integer": "number", "boolean": "boolean", "enum": "choice", "json": "longText"}

func (f *settingsFacet) declarationOut(d settings.Declaration) value.Struct {
	m := map[string]any{"name": d.Key, "label": d.Title, "description": opt(d.Description),
		"kind": f.t.Enum("ArgumentKind." + argumentKinds[d.Type]), "required": false}
	if d.Default != nil && !d.Secret() {
		m["default"] = f.valueOut(d.Default)
	}
	if len(d.Enum) > 0 {
		cs := make([]any, len(d.Enum))
		for i, e := range d.Enum {
			cs[i] = f.valueOut(e)
		}
		m["choices"] = cs
	}
	return f.mustStruct("Argument", m)
}

func (f *settingsFacet) out(r settings.Resolved) value.Struct {
	m := map[string]any{"namespace": r.Declaration.Namespace, "key": r.Declaration.Key, "declaration": f.declarationOut(r.Declaration)}
	if r.Value != nil {
		m["value"] = f.valueOut(r.Value)
	}
	if r.From != "" {
		m["from"] = f.t.Enum("Scope." + string(r.From))
	}
	return f.mustStruct("Setting", m)
}

func (f *settingsFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "SettingKey")
	if err != nil {
		return nil, err
	}
	ns := sval.String(in, "namespace")
	if err := c.pluginNamespace(ns); err != nil {
		return nil, err
	}
	t, err := f.target(ctx, c, in)
	if err != nil {
		return nil, err
	}
	r, err := f.d.Settings.Get(ctx, ns, sval.String(in, "key"), t)
	if err != nil {
		return nil, err
	}
	return f.out(r), nil
}

func (f *settingsFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "SettingsQuery")
	if err != nil {
		return nil, err
	}
	ns := sval.String(in, "namespace")
	if err := c.pluginNamespace(ns); err != nil {
		return nil, err
	}
	t, err := f.target(ctx, c, in)
	if err != nil {
		return nil, err
	}
	rs, err := f.d.Settings.List(ctx, ns, t)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(rs))
	for i, r := range rs {
		out[i] = f.out(r)
	}
	return out, nil
}

// at reads where a write goes and checks the caller may write there.
func (f *settingsFacet) at(ctx context.Context, c caller, ns string, in map[string]any) (settings.At, error) {
	at := settings.At{Scope: settings.Scope(f.t.EnumName(in["scope"]))}
	if err := c.pluginNamespace(ns); err != nil {
		return at, err
	}
	switch at.Scope {
	case settings.ScopeDefault:
		if !c.ownsNamespace(ns) {
			return at, session.Errorf(status.PermissionDenied, "a default of %s is changed by %s or an administrator", ns, ns)
		}
	case settings.ScopeGlobal:
		if !c.admin {
			return at, session.Errorf(status.PermissionDenied, "a global value is set by an administrator")
		}
	case settings.ScopeSpace:
		id, ok := uuidIn(in["space"])
		if !ok {
			return at, invalid("a space's value names the space")
		}
		if err := f.need(ctx, c, SpaceURI(id), api.LevelManage); err != nil {
			return at, err
		}
		at.Space = id
	case settings.ScopeUser:
		at.Principal = c.ownPrincipal()
		if at.Principal == "" {
			return at, invalid("the caller has no values of its own; use another scope")
		}
	default:
		return at, invalid("a scope is default, global, space or user")
	}
	return at, nil
}

func (f *settingsFacet) auditAt(ctx context.Context, c caller, action, ns, key string, at settings.At, err error) {
	switch at.Scope {
	case settings.ScopeGlobal, settings.ScopeDefault:
		f.audit(ctx, c, action, "plugin://"+ns, api.Values{"key": key, "scope": string(at.Scope)}, err)
	case settings.ScopeSpace:
		f.audit(ctx, c, action, SpaceURI(at.Space), api.Values{"namespace": ns, "key": key}, err)
	}
}

func (f *settingsFacet) set(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "SetSetting")
	if err != nil {
		return nil, err
	}
	ns, key := sval.String(in, "namespace"), sval.String(in, "key")
	at, err := f.at(ctx, c, ns, in)
	if err != nil {
		return nil, err
	}
	v, err := f.valueIn(in["value"])
	if err != nil {
		return nil, err
	}
	by := c.Principal
	if c.Plugin != "" {
		by = "plugin:" + c.Plugin
	}
	err = f.d.Settings.Set(ctx, ns, key, at, v, by)
	f.auditAt(ctx, c, "settings.set", ns, key, at, err)
	return nil, err
}

func (f *settingsFacet) reset(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "ResetSetting")
	if err != nil {
		return nil, err
	}
	ns, key := sval.String(in, "namespace"), sval.String(in, "key")
	at, err := f.at(ctx, c, ns, in)
	if err != nil {
		return nil, err
	}
	_, err = f.d.Settings.Reset(ctx, ns, key, at)
	f.auditAt(ctx, c, "settings.reset", ns, key, at, err)
	return nil, err
}

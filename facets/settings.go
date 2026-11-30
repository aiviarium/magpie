package facets

import (
	"context"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/settings"
)

// rookery.settings: settings resolve for the caller through the layers
// of the place they read at (settings.Chain). Writes:
//
//   - default: the namespace's owner (the plugin, or node:<namespace>) or
//     an administrator;
//   - global: an administrator;
//   - host: an administrator, or those who manage the host;
//   - space: those who manage the space;
//   - user: the caller, for themselves;
//   - member: the caller, for themselves in a space they may view.
//
// A plugin's host half reads and writes its own namespace only.
type settingsFacet struct{ base }

func buildSettings(d Deps) (*node.Facet, error) {
	if d.Settings == nil {
		return nil, nil
	}
	f := &settingsFacet{newBase(d, interfaces.Settings, "rookery.settings")}
	return f.bind(interfaces.Settings, "rookery.settings", map[string]handler{
		"Settings.get":        f.get,
		"Settings.list":       f.list,
		"Settings.set":        f.set,
		"Settings.reset":      f.reset,
		"Settings.namespaces": f.namespaces,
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

// hostIn reads a host's id as the hex Rookery names hosts by.
func hostIn(v any) string {
	s, _ := v.(string)
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), "-", ""))
}

// target is where a read happens; a space needs view on it, a machine
// too.
func (f *settingsFacet) target(ctx context.Context, c caller, in map[string]any) (settings.Target, error) {
	t := settings.Target{Principal: c.ownPrincipal()}
	if id, ok := uuidIn(in["space"]); ok {
		if err := f.need(ctx, c, SpaceURI(id), api.LevelView); err != nil {
			return t, err
		}
		t.Space = &id
	}
	if h := hostIn(in["host"]); h != "" {
		if err := f.need(ctx, c, "host://"+h, api.LevelView); err != nil {
			return t, err
		}
		t.Host = h
	}
	return t, nil
}

// may reports whether the caller may write at a layer: the rules of at
// without the errors.
func (f *settingsFacet) may(ctx context.Context, c caller, ns string, a settings.At) bool {
	if c.pluginNamespace(ns) != nil {
		return false
	}
	switch a.Scope {
	case settings.ScopeDefault:
		return c.ownsNamespace(ns)
	case settings.ScopeGlobal:
		return c.admin
	case settings.ScopeHost:
		return f.need(ctx, c, "host://"+a.Host, api.LevelManage) == nil
	case settings.ScopeSpace:
		return f.need(ctx, c, SpaceURI(a.Space), api.LevelManage) == nil
	case settings.ScopeUser, settings.ScopeMember:
		return a.Principal != "" && a.Principal == c.ownPrincipal()
	}
	return false
}

func (f *settingsFacet) layerOut(a settings.At, set bool, v any, locked bool) value.Struct {
	m := map[string]any{"scope": f.t.Enum("Scope." + string(a.Scope)), "set": set, "locked": locked}
	switch a.Scope {
	case settings.ScopeSpace, settings.ScopeMember:
		m["space"] = value.UUID(a.Space)
	case settings.ScopeHost:
		m["host"] = a.Host
	}
	if v != nil {
		m["value"] = f.valueOut(v)
	}
	return f.mustStruct("SettingLayer", m)
}

func (f *settingsFacet) declOut(d settings.Declaration) value.Struct {
	scopes := d.Scopes
	if len(scopes) == 0 {
		for _, s := range []settings.Scope{settings.ScopeGlobal, settings.ScopeSpace, settings.ScopeUser, settings.ScopeMember} {
			if d.Allows(s) {
				scopes = append(scopes, s)
			}
		}
	}
	sc := make([]any, len(scopes))
	for i, s := range scopes {
		sc[i] = f.t.Enum("Scope." + string(s))
	}
	choices := make([]any, len(d.Enum))
	for i, e := range d.Enum {
		choices[i] = e
	}
	m := map[string]any{"title": d.Title, "type": d.Type, "choices": choices, "scopes": sc}
	for k, v := range map[string]string{"description": d.Description, "category": d.Category, "unit": d.Unit} {
		if v != "" {
			m[k] = v
		}
	}
	if d.Default != nil && !d.Secret() {
		m["default"] = f.valueOut(d.Default)
	}
	if d.Minimum != nil {
		m["minimum"] = *d.Minimum
	}
	if d.Maximum != nil {
		m["maximum"] = *d.Maximum
	}
	return f.mustStruct("SettingDeclaration", m)
}

// out is a setting with its layers and the ones the caller may write.
// writable caches may per layer for one call.
func (f *settingsFacet) out(ctx context.Context, c caller, r settings.Resolved, writable map[string]bool) value.Struct {
	d := r.Declaration
	m := map[string]any{"namespace": d.Namespace, "key": d.Key, "declaration": f.declOut(d), "locked": r.Locked}
	if r.Value != nil {
		m["value"] = f.valueOut(r.Value)
	}
	if r.From != "" {
		m["from"] = f.t.Enum("Scope." + string(r.From))
	}
	layers, editable := []any{}, []any{}
	for _, l := range r.Layers {
		layers = append(layers, f.layerOut(l.At, l.Set, l.Value, l.Locked))
		if l.At.Scope == settings.ScopeDefault {
			continue
		}
		k := string(l.At.Scope) + "|" + l.At.Subject()
		ok, seen := writable[k]
		if !seen {
			ok = f.may(ctx, c, d.Namespace, l.At)
			writable[k] = ok
		}
		if ok {
			editable = append(editable, f.layerOut(l.At, false, nil, false))
		}
	}
	m["layers"], m["editable"] = layers, editable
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
	return f.out(ctx, c, r, map[string]bool{}), nil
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
	writable := map[string]bool{}
	out := make([]any, len(rs))
	for i, r := range rs {
		out[i] = f.out(ctx, c, r, writable)
	}
	return out, nil
}

func (f *settingsFacet) namespaces(ctx context.Context, _ *session.ServerCall, c caller) (any, error) {
	ns, err := f.d.Settings.Namespaces(ctx)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, n := range ns {
		if c.pluginNamespace(n.Namespace) != nil {
			continue
		}
		out = append(out, f.mustStruct("SettingNamespace", map[string]any{"namespace": n.Namespace, "count": int64(n.Count)}))
	}
	return out, nil
}

// at reads where a write goes and checks the caller may write there.
func (f *settingsFacet) at(ctx context.Context, c caller, ns string, in map[string]any) (settings.At, error) {
	at := settings.At{Scope: settings.Scope(f.t.EnumName(in["scope"]))}
	if err := c.pluginNamespace(ns); err != nil {
		return at, err
	}
	space := func(l api.Level) error {
		id, ok := uuidIn(in["space"])
		if !ok {
			return invalid("a %s value names the space", at.Scope)
		}
		at.Space = id
		return f.need(ctx, c, SpaceURI(id), l)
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
	case settings.ScopeHost:
		if at.Host = hostIn(in["host"]); at.Host == "" {
			return at, invalid("a machine's value names the host")
		}
		if err := f.need(ctx, c, "host://"+at.Host, api.LevelManage); err != nil {
			return at, err
		}
	case settings.ScopeSpace:
		if err := space(api.LevelManage); err != nil {
			return at, err
		}
	case settings.ScopeUser, settings.ScopeMember:
		at.Principal = c.ownPrincipal()
		if at.Principal == "" {
			return at, invalid("the caller has no values of its own; use another scope")
		}
		if at.Scope == settings.ScopeMember {
			if err := space(api.LevelView); err != nil {
				return at, err
			}
		}
	default:
		return at, invalid("a scope is default, global, host, space, user or member")
	}
	return at, nil
}

func (f *settingsFacet) auditAt(ctx context.Context, c caller, action, ns, key string, at settings.At, err error) {
	switch at.Scope {
	case settings.ScopeGlobal, settings.ScopeDefault:
		f.audit(ctx, c, action, "plugin://"+ns, api.Values{"key": key, "scope": string(at.Scope)}, err)
	case settings.ScopeHost:
		f.audit(ctx, c, action, "host://"+at.Host, api.Values{"namespace": ns, "key": key}, err)
	case settings.ScopeSpace:
		f.audit(ctx, c, action, SpaceURI(at.Space), api.Values{"namespace": ns, "key": key}, err)
	}
}

// ChangedEvent is published on rookery.events when a value is set or
// taken away. It names the setting and the layer, not the value: what a
// setting resolves to depends on who asks, so a listener reads it again.
const ChangedEvent = "rookery.settings.changed"

func (f *settingsFacet) changed(ctx context.Context, c caller, ns, key string, at settings.At) {
	p := map[string]any{"namespace": ns, "key": key, "scope": string(at.Scope)}
	var aud api.Audience
	switch at.Scope {
	case settings.ScopeUser:
		aud.Principals = []string{at.Principal}
	case settings.ScopeMember:
		aud.Principals = []string{at.Principal}
		p["space"] = SpaceURI(at.Space)
	case settings.ScopeSpace:
		aud.Space = SpaceURI(at.Space)
		p["space"] = aud.Space
	case settings.ScopeHost:
		p["host"] = at.Host
	}
	src := c.Principal
	if c.Plugin != "" {
		src = "plugin:" + c.Plugin
	}
	f.d.Platform.Events().Publish(ctx, api.Event{Name: ChangedEvent, At: time.Now().UTC(), Source: src, Payload: p, Audience: aud})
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
	locked, _ := in["locked"].(bool)
	err = f.d.Settings.Set(ctx, ns, key, at, v, locked, by)
	f.auditAt(ctx, c, "settings.set", ns, key, at, err)
	if err == nil {
		f.changed(ctx, c, ns, key, at)
	}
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
	gone, err := f.d.Settings.Reset(ctx, ns, key, at)
	f.auditAt(ctx, c, "settings.reset", ns, key, at, err)
	if err == nil && gone {
		f.changed(ctx, c, ns, key, at)
	}
	return nil, err
}

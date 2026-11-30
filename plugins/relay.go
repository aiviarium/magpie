package plugins

import (
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/web"
	"github.com/aiviarium/sparrow/go/wire"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/exthost"
)

// FacetPrefix starts the name of every plugin facet.
const FacetPrefix = "rookery.p."

// PluginOf is the plugin a facet name belongs to: rookery.p.<plugin> or
// rookery.p.<plugin>.<service>.
func PluginOf(facet string) (string, bool) {
	rest, ok := strings.CutPrefix(facet, FacetPrefix)
	if !ok || rest == "" {
		return "", false
	}
	p, _, _ := strings.Cut(rest, ".")
	return p, true
}

// Facets are the plugin facets node rookery publishes at the hub: each
// facet the host half of a running plugin publishes, with the same
// definition, its calls relayed to the host. The main facet of a plugin
// with a client half carries it in web.modules.
func (m *Manager) Facets() []*node.Facet {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.facets))
	for n := range m.facets {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*node.Facet, 0, len(names))
	for _, n := range names {
		out = append(out, m.facets[n].facet)
	}
	return out
}

// refresh rebuilds the published facets from the host's schema. A
// facet whose definition did not change keeps its *node.Facet, so the
// hub sees no change.
func (m *Manager) refresh(s *session.Session) {
	m.refreshing.Lock()
	defer m.refreshing.Unlock()
	want := map[string]*schema.Facet{}
	m.mu.Lock()
	active := map[string]*running{}
	for id, r := range m.active {
		active[id] = r
	}
	m.mu.Unlock()
	if s != nil {
		for id, r := range active {
			for _, name := range r.facets {
				if p, ok := PluginOf(name); !ok || p != id {
					continue
				}
				if f := s.PeerFacet(name); f != nil {
					want[name] = f
				}
			}
		}
	}
	next := map[string]*published{}
	changed := false
	for name, f := range want {
		plugin, _ := PluginOf(name)
		def := f.Clone()
		def.ID = 0
		if def.Annotations == nil {
			def.Annotations = schema.Annotations{}
		}
		if name == FacetPrefix+plugin {
			if mod := m.ModuleOf(plugin); mod != nil {
				def.Annotations[web.AnnModules] = cbor.AppendRaw(cbor.AppendArrayHead(nil, 1), mod.Entry)
			}
		}
		key, err := def.CanonicalBytes()
		if err != nil {
			m.log.Warn("a plugin facet does not encode", "facet", name, "err", err)
			continue
		}
		m.mu.Lock()
		old := m.facets[name]
		m.mu.Unlock()
		if old != nil && old.key == string(key) {
			next[name] = old
			continue
		}
		nf, err := m.relayFacet(def, plugin)
		if err != nil {
			m.log.Warn("cannot publish a plugin facet", "facet", name, "err", err)
			continue
		}
		next[name] = &published{key: string(key), facet: nf}
		changed = true
	}
	m.mu.Lock()
	if len(next) != len(m.facets) {
		changed = true
	}
	m.facets = next
	m.mu.Unlock()
	if changed {
		m.signal()
	}
}

// levelOf is a method's sparrow.level, "use" when it has none. The hub
// lets only those who manage rookery.* call a method at manage, and the
// relay checks it again before it forwards the call.
func levelOf(mt *schema.Method) string {
	raw, ok := mt.Annotations["sparrow.level"]
	if !ok {
		return "use"
	}
	s, err := cbor.NewDecoder(raw).Text()
	if err != nil {
		return "use"
	}
	return s
}

// relayFacet is def with a relaying handler on every method.
func (m *Manager) relayFacet(def *schema.Facet, plugin string) (*node.Facet, error) {
	b := node.NewFacet(def.Name, def.Version)
	svc := b.Service("relay")
	for i := range def.Services {
		for j := range def.Services[i].Methods {
			mt := &def.Services[i].Methods[j]
			h := &relay{m: m, plugin: plugin, facet: def.Name, manage: levelOf(mt) != "use"}
			svc.RawMethod(def.Services[i].Name+"."+mt.Name, node.Unit, node.Unit, h, node.MethodID(mt.ID))
		}
	}
	nf, err := b.Build()
	if err != nil {
		return nil, err
	}
	nf.Def = *def
	return nf, nil
}

// relay forwards a call from the hub to the host half (core 10.5), as
// the caller: Go issues a token that names the plugin and the person,
// which the host stamps on what the plugin calls back.
type relay struct {
	m      *Manager
	plugin string
	facet  string
	manage bool
}

func (r *relay) ServeCall(ctx context.Context, c *session.ServerCall) {
	fail := func(err error) {
		if !c.Notification() {
			_ = c.Fail(err)
		}
	}
	who, err := r.check(ctx, c)
	if err != nil {
		fail(err)
		return
	}
	s := r.m.o.Host.Current()
	if s == nil {
		fail(session.Errorf(status.Unavailable, "the extension host is starting"))
		return
	}
	pf := s.PeerFacet(r.facet)
	if pf == nil {
		fail(session.Errorf(status.Unavailable, "plugin %s is not running", r.plugin))
		return
	}
	token, revoke := r.m.o.Host.Tokens().Issue(exthost.Grant{Plugin: r.plugin, Permissions: r.m.permissions(r.plugin), Principal: who.Principal})
	defer revoke()
	md := wire.Metadata{}
	exthost.SetText(md, exthost.TokenKey, token)
	if who.Principal != "" {
		exthost.SetText(md, exthost.PrincipalKey, who.Principal)
	}
	if space := spaceOf(ctx, r.m.o.Platform, c.Metadata(), who); space != "" {
		exthost.SetText(md, exthost.SpaceKey, space)
	}
	req := session.ForwardRequest(c, pf.ID, md)
	if c.Notification() {
		_ = s.NotifyRaw(req)
		return
	}
	if deadline, ok := c.Deadline(); ok {
		md.SetDeadline(uint64(max(time.Until(deadline).Milliseconds(), 1)))
	}
	md.SetCredit(c.CallerCredit())
	req.Metadata = md
	out, err := s.OpenRaw(context.WithoutCancel(ctx), req, &session.CallOptions{ManualCredit: true})
	if err != nil {
		code := session.Code(err)
		if code != status.MessageTooLarge && code != status.ResourceExhausted {
			code = status.Unavailable
		}
		fail(session.Errorf(code, "cannot reach plugin %s: %v", r.plugin, err))
		return
	}
	_ = session.Relay(ctx, c, out)
}

// spaceOf is the space the call is made in, as a dashed UUID: the one the
// caller named in rookery.space, if they may view it. A space they may
// not view, or a malformed one, is left out rather than refused, so a
// plugin never acts in a space its caller cannot see.
func spaceOf(ctx context.Context, p api.Facilities, md wire.Metadata, who api.Actor) string {
	raw := exthost.Text(md, exthost.SpaceKey)
	if raw == "" {
		return ""
	}
	h := strings.ReplaceAll(raw, "-", "")
	var id [16]byte
	if len(h) != 32 {
		return ""
	}
	if _, err := hex.Decode(id[:], []byte(h)); err != nil {
		return ""
	}
	if !who.Local {
		if p == nil || who.Principal == "" {
			return ""
		}
		lvl, err := p.Access().Level(ctx, who.Principal, "space://"+hex.EncodeToString(id[:]))
		if err != nil || lvl < api.LevelView {
			return ""
		}
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16])
}

// check is who may call: a person who is not disabled (recorded as
// seen), a node, or the local socket; for a method at manage, an
// administrator.
func (r *relay) check(ctx context.Context, c *session.ServerCall) (api.Actor, error) {
	if r.m.o.Caller == nil {
		return api.Actor{}, session.Errorf(status.PermissionDenied, "no caller")
	}
	a := r.m.o.Caller(ctx, c)
	if a.Local {
		return api.Actor{Principal: "local", Local: true}, nil
	}
	if a.Plugin != "" {
		return api.Actor{}, session.Errorf(status.PermissionDenied, "a plugin calls another through its services")
	}
	users := r.m.o.Platform.Users()
	switch {
	case strings.HasPrefix(a.Principal, "user:"):
		u, err := users.Seen(ctx, a.Principal)
		if err != nil {
			return api.Actor{}, session.Errorf(status.Unavailable, "%v", err)
		}
		if u.Disabled {
			return api.Actor{}, session.Errorf(status.PermissionDenied, "%s is disabled", a.Principal)
		}
	case strings.HasPrefix(a.Principal, "node:"):
	default:
		return api.Actor{}, session.Errorf(status.Unauthenticated, "the call names no principal")
	}
	if r.manage {
		ok, err := api.IsAdmin(ctx, users, a)
		if err != nil {
			return api.Actor{}, session.Errorf(status.Unavailable, "%v", err)
		}
		if !ok {
			return api.Actor{}, session.Errorf(status.PermissionDenied, "only an administrator may call this method of %s", r.plugin)
		}
	}
	return a, nil
}

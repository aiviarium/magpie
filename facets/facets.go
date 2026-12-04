// Package facets serves the platform's facilities as Rookery's facets on
// node rookery: rookery.jobs, rookery.topics, rookery.events,
// rookery.notify, rookery.storage, rookery.audit, rookery.users and
// rookery.access, each implementing its interface of the same name.
//
// Who may do what:
//
//   - Rookery itself (node:rookery) and the local socket hold every level.
//   - Members of the built-in group admins do too.
//   - A person (user:<sub>) is recorded on each call (Users.Seen); one who
//     is disabled is refused everything.
//   - Names that are "the caller's own" (job kinds, leases, topics, events,
//     storage namespaces, audit actions) start with the caller's
//     namespace and a dot: the node id for node:<id>, user.<sub> for a
//     person. Trusted callers and admins use any name.
//   - Records with a subject (jobs, stored values of a space) are checked
//     against the grants on the subject (Access.Level).
package facets

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/blobs"
	"github.com/aiviarium/rookery/platform/connections"
	"github.com/aiviarium/rookery/platform/data"
	"github.com/aiviarium/rookery/platform/documents"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/internal/codes"
	"github.com/aiviarium/rookery/platform/issues"
	"github.com/aiviarium/rookery/platform/messages"
	"github.com/aiviarium/rookery/platform/rawsql"
	"github.com/aiviarium/rookery/platform/schedules"
	"github.com/aiviarium/rookery/platform/settings"
	"github.com/aiviarium/rookery/platform/sources"
)

// Deps is what the facets use.
type Deps struct {
	Platform api.Facilities
	// Caller says who a call acts for.
	Caller func(ctx context.Context, call *session.ServerCall) api.Actor
	Log    *slog.Logger

	// The platform's parts beyond the facilities. A facet whose part is
	// nil is not built, so a server or a test can publish a subset.
	// Data serves rookery.data (Rows, Live) and rookery.spaces.
	Data *data.Data
	// Entities, Schedules and SQL serve rookery.entities,
	// rookery.schedules and the Sql service of rookery.data (SqlHandlers).
	Entities  *entities.Entities
	Schedules *schedules.Schedules
	SQL       *rawsql.SQL
	// Settings, Connections and Blobs serve rookery.settings,
	// rookery.connections and rookery.blobs.
	Settings    *settings.Settings
	Connections *connections.Connections
	Blobs       *blobs.Blobs
	// Documents serves rookery.documents.
	Documents *documents.Documents
	// Issues serves rookery.issues.
	Issues *issues.Issues
	// Messages serves rookery.messages.
	Messages *messages.Messages
	// Sources serves rookery.sources.
	Sources *sources.Sources
	// Identity manages the identity provider's accounts (Directory of
	// rookery.users) and gives people's records their names; nil when the
	// provider is one Rookery does not set up.
	Identity api.IdentityProvider

	profiles *profiles
	people   *people
}

// Names of the facilities' facets Build always makes, in its order.
var Names = []string{"rookery.access", "rookery.audit", "rookery.events", "rookery.jobs", "rookery.notify",
	"rookery.secrets", "rookery.storage", "rookery.topics", "rookery.users"}

// builders make every facet, by name. The facilities' are always made; a
// part's builder returns nil, nil when its part is not in Deps.
var builders = []struct {
	name  string
	build func(Deps) (*node.Facet, error)
}{
	{"rookery.access", buildAccess},
	{"rookery.audit", buildAudit},
	{"rookery.blobs", buildBlobs},
	{"rookery.connections", buildConnections},
	{"rookery.data", buildData},
	{"rookery.documents", buildDocuments},
	{"rookery.entities", buildEntities},
	{"rookery.events", buildEvents},
	{"rookery.issues", buildIssues},
	{"rookery.messages", buildMessages},
	{"rookery.sources", buildSources},
	{"rookery.jobs", buildJobs},
	{"rookery.notify", buildNotify},
	{"rookery.schedules", buildSchedules},
	{"rookery.secrets", buildSecrets},
	{"rookery.settings", buildSettings},
	{"rookery.spaces", buildSpaces},
	{"rookery.storage", buildStorage},
	{"rookery.topics", buildTopics},
	{"rookery.users", buildUsers},
}

// Build makes the facets. It starts nothing.
func Build(d Deps) ([]*node.Facet, error) {
	if d.Platform == nil || d.Caller == nil {
		return nil, errors.New("facets: a platform and a caller are required")
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Identity != nil {
		d.profiles = &profiles{idp: d.Identity, failed: map[string]time.Time{}}
	}
	d.people = &people{seen: map[[16]byte]string{}}
	out := make([]*node.Facet, 0, len(builders))
	for _, b := range builders {
		f, err := b.build(d)
		if err != nil {
			return nil, fmt.Errorf("facet %s: %w", b.name, err)
		}
		if f != nil {
			out = append(out, f)
		}
	}
	return out, nil
}

// base is what every facet shares.
type base struct {
	d Deps
	t *sval.Types
}

func newBase(d Deps, def *interfaces.Def, name string) base {
	return base{d: d, t: sval.New(conform.Facet(def, name))}
}

// handler is a method's body: the caller is checked and recorded first,
// and errors are turned into core status codes.
type handler func(ctx context.Context, call *session.ServerCall, who caller) (any, error)

// caller is who a call acts for, and whether they hold every level.
type caller struct {
	api.Actor
	admin bool
	// guest: a person a peer hub vouches for (api.GuestOf), who calls only
	// guestMethods.
	guest bool
}

// guestMethods are what a guest from another hub may call: finding
// people, the spaces they were let into and the settings there. A guest
// has no personal settings layers (caller.ownPrincipal).
var guestMethods = map[string]bool{
	"rookery.users/Users.search":           true,
	"rookery.spaces/Spaces.list":           true,
	"rookery.spaces/Spaces.get":            true,
	"rookery.settings/Settings.get":        true,
	"rookery.settings/Settings.list":       true,
	"rookery.settings/Settings.namespaces": true,
}

// pluginNeeds is the permission of plugin.json a plugin's host half
// needs to call a facet, or one of its services (facet/Service). A facet
// that is not here is refused to plugins, except those of pluginFree.
var pluginNeeds = map[string]string{
	"rookery.data":      "data",
	"rookery.data/Sql":  "sql",
	"rookery.spaces":    "data",
	"rookery.entities":  "data",
	"rookery.documents": "data",
	"rookery.issues":    "data",
	"rookery.messages":  "data",
	"rookery.sources":   "data",
	"rookery.storage":   "storage",
	"rookery.blobs":     "storage",
	"rookery.jobs":      "jobs",
	"rookery.schedules": "jobs",
	"rookery.secrets":   "secrets:read",
	"rookery.users":     "people:view",
	"rookery.hosts":     "hosts:view",
}

// pluginFreeMethods are methods (facet/Service.method) every plugin may
// call on a facet that otherwise needs a permission.
var pluginFreeMethods = map[string]bool{"rookery.users/Users.me": true}

// pluginFree are the facets every plugin may call: what they hold is the
// plugin's own (its settings, its types of connection, its topics and
// events, its audit entries).
var pluginFree = map[string]bool{"rookery.settings": true, "rookery.connections": true, "rookery.topics": true,
	"rookery.events": true, "rookery.notify": true, "rookery.audit": true}

// PluginMay checks that a plugin's manifest asks for the permission a
// method (Service.method) of a facet needs, for facets served outside this
// package on the extension host's pipe.
func PluginMay(a api.Actor, facet, method string) error { return pluginMay(a, facet, method) }

// pluginMay checks that a plugin's manifest asks for the permission a
// method (Service.method) of a facet needs.
func pluginMay(a api.Actor, facet, method string) error {
	if pluginFreeMethods[facet+"/"+method] {
		return nil
	}
	service, _, _ := strings.Cut(method, ".")
	need, ok := pluginNeeds[facet+"/"+service]
	if !ok {
		need, ok = pluginNeeds[facet]
	}
	if !ok {
		if pluginFree[facet] {
			return nil
		}
		return session.Errorf(status.PermissionDenied, "a plugin does not call %s", facet)
	}
	for _, p := range a.Permissions {
		if p == need {
			return nil
		}
	}
	return session.Errorf(status.PermissionDenied, "plugin %s calls %s %s, which needs the permission %s in its plugin.json", a.Plugin, facet, method, need)
}

func (b base) bind(def *interfaces.Def, name string, hs map[string]handler) (*node.Facet, error) {
	m := make(map[string]session.Handler, len(hs))
	for n, h := range hs {
		m[n] = session.HandlerFunc(func(ctx context.Context, call *session.ServerCall) (any, error) {
			who, err := b.who(ctx, call)
			if err != nil {
				return nil, wire(err)
			}
			if who.guest && !guestMethods[name+"/"+n] {
				return nil, session.Errorf(status.PermissionDenied, "a guest from another hub does not call %s %s", name, n)
			}
			if who.ForPlugin() {
				if err := pluginMay(who.Actor, name, n); err != nil {
					return nil, err
				}
			}
			out, err := h(ctx, call, who)
			return out, wire(err)
		})
	}
	return conform.Bind(def, name, m)
}

// who is the call's actor. A person is recorded, and refused once
// disabled.
func (b base) who(ctx context.Context, call *session.ServerCall) (caller, error) {
	a := b.d.Caller(ctx, call)
	if a.Trusted() {
		return caller{Actor: a, admin: true}, nil
	}
	if a.ForPlugin() && a.Principal == "" {
		// A plugin serving no one: its own namespace, and what its
		// grants give plugin:<id>.
		return caller{Actor: a}, nil
	}
	switch {
	case strings.HasPrefix(a.Principal, "user:"):
		u, err := b.d.Platform.Users().Seen(ctx, a.Principal)
		if err != nil {
			return caller{}, err
		}
		if u.Disabled {
			return caller{}, session.Errorf(status.PermissionDenied, "%s is disabled", a.Principal)
		}
		b.indexPerson(ctx, b.fill(ctx, u))
	case strings.HasPrefix(a.Principal, "node:"):
	default:
		if _, _, ok := api.GuestOf(a.Principal); ok && !a.ForPlugin() {
			// The peer hub's groups mean nothing here.
			a.Groups = nil
			return caller{Actor: a, guest: true}, nil
		}
		return caller{}, session.Errorf(status.Unauthenticated, "the call names no principal")
	}
	if a.ForPlugin() {
		// A plugin acting for a person is never an administrator, even
		// for one who is: it reaches what the person may, in its own
		// namespace.
		return caller{Actor: a}, nil
	}
	admin, err := api.IsAdmin(ctx, b.d.Platform.Users(), a)
	return caller{Actor: a, admin: admin}, err
}

// namespace is the prefix of the caller's own names, "" for one who may
// use any.
func (c caller) namespace() string {
	if c.admin {
		return ""
	}
	if c.Plugin != "" {
		return c.Plugin
	}
	if id, ok := strings.CutPrefix(c.Principal, "node:"); ok {
		return id
	}
	return "user." + strings.TrimPrefix(c.Principal, "user:")
}

// own checks that a name is the caller's.
func (c caller) own(what, name string) error {
	if name == "" {
		return session.Errorf(status.InvalidArgument, "the %s has no name", what)
	}
	ns := c.namespace()
	if ns == "" || strings.HasPrefix(name, ns+".") {
		return nil
	}
	return session.Errorf(status.PermissionDenied, "%s %q is not in %s's namespace, %s.*", what, name, c.Principal, ns)
}

// person is the caller's principal when it is a person's.
func (c caller) person() (string, error) {
	if strings.HasPrefix(c.Principal, "user:") {
		return c.Principal, nil
	}
	return "", session.Errorf(status.PermissionDenied, "%s is not a person, who has an inbox and a profile", c.Principal)
}

// level is the caller's level on a resource.
func (b base) level(ctx context.Context, c caller, resource string) (api.Level, error) {
	if c.admin {
		return api.LevelManage, nil
	}
	if c.Plugin != "" && c.Principal == "" {
		return b.d.Platform.Access().Level(ctx, "plugin:"+c.Plugin, resource)
	}
	return b.d.Platform.Access().Level(ctx, c.Principal, resource)
}

// need refuses a caller without a level on a resource.
func (b base) need(ctx context.Context, c caller, resource string, l api.Level) error {
	have, err := b.level(ctx, c, resource)
	if err != nil {
		return err
	}
	if have < l {
		return b.denied(resource, l)
	}
	return nil
}

func (b base) denied(resource string, l api.Level) error {
	return b.t.Error(status.PermissionDenied, fmt.Sprintf("this needs %s on %s", l, resource), "denied", "Denied",
		map[string]any{"resource": resource, "need": b.levelOut(l)})
}

// audit records a call of Rookery's own at manage level.
func (b base) audit(ctx context.Context, c caller, action, subject string, details api.Values, err error) {
	e := api.AuditEntry{Actor: c.Principal, Action: action, Subject: subject, Details: details, Outcome: codes.Failure(err)}
	if e.Details == nil {
		e.Details = api.Values{}
	}
	if _, rerr := b.d.Platform.Audit().Record(ctx, e); rerr != nil {
		b.d.Log.Warn("cannot record an audit entry", "action", action, "err", rerr)
	}
}

// wire turns an error into a call error with a core status code.
func wire(err error) error {
	if err == nil {
		return nil
	}
	var se *session.Error
	if errors.As(err, &se) {
		return se
	}
	return &session.Error{Code: codes.Of(err), Message: err.Error()}
}

func invalid(format string, args ...any) error {
	return session.Errorf(status.InvalidArgument, format, args...)
}

// ---- values

func (b base) input(call *session.ServerCall, typ string) (map[string]any, error) {
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	return b.t.Fields(typ, in)
}

func (b base) mustStruct(typ string, fields map[string]any) value.Struct {
	return b.t.MustStruct(typ, fields)
}

// valueOut is an api.Value as the core type Value.
func (b base) valueOut(v api.Value) value.Union { return sval.ValueOut(b.t, v) }

func (b base) valuesOut(vs api.Values) map[string]any { return sval.ValuesOut(b.t, vs) }

// valueIn reads the core type Value.
func (b base) valueIn(v any) (api.Value, error) { return sval.ValueIn(b.t, v) }

// valuesIn reads the core type ValueMap.
func (b base) valuesIn(v any) (api.Values, error) { return sval.ValuesIn(b.t, v) }

func (b base) failureOut(f *api.Failure) any {
	if f == nil {
		return nil
	}
	m := map[string]any{"status": f.Code, "message": f.Message}
	if f.Reason != "" {
		m["detail"] = b.t.MustUnion("ErrorDetail", "precondition",
			b.mustStruct("Precondition", map[string]any{"reason": f.Reason, "message": f.Message}))
	}
	return b.mustStruct("Failure", m)
}

func (b base) failureIn(v any) (api.Failure, error) {
	m, err := b.t.Fields("Failure", v)
	if err != nil {
		return api.Failure{}, err
	}
	f := api.Failure{Code: sval.Uint(m, "status"), Message: sval.String(m, "message")}
	if name, d := b.t.Variant("ErrorDetail", m["detail"]); name == "precondition" {
		if p, err := b.t.Fields("Precondition", d); err == nil {
			f.Reason = sval.String(p, "reason")
		}
	}
	return f, nil
}

func (b base) progressOut(p *api.Progress) any {
	if p == nil {
		return nil
	}
	m := map[string]any{"done": p.Done}
	if p.Total > 0 {
		m["total"] = p.Total
	}
	if p.Note != "" {
		m["note"] = p.Note
	}
	return b.mustStruct("Progress", m)
}

func (b base) levelOut(l api.Level) any {
	if l == api.LevelNone {
		return nil
	}
	return b.t.Enum("Level." + l.String())
}

func (b base) levelIn(v any) (api.Level, error) {
	l, ok := api.ParseLevel(b.t.EnumName(v))
	if !ok || l == api.LevelNone {
		return 0, invalid("a level is view, use or manage")
	}
	return l, nil
}

// logLevel is a log level's sigil; one this side does not know is info.
func (b base) logLevel(l string) uint64 {
	if id, ok := b.t.Sigil("LogLevel." + l); ok {
		return id
	}
	return b.t.Enum("LogLevel.info")
}

func (b base) grantOut(g api.ResourceGrant) value.Struct {
	return b.mustStruct("Grant", map[string]any{"principal": g.Principal, "resource": g.Resource,
		"level": b.levelOut(g.Level), "createdAt": g.CreatedAt, "createdBy": g.CreatedBy})
}

// timeIn reads a time field, zero when absent.
func timeIn(v any) time.Time {
	switch t := v.(type) {
	case cbor.Time:
		return t.Time().UTC()
	case time.Time:
		return t
	}
	return time.Time{}
}

// opt is nil for a zero value, so an optional field is left out.
func opt[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

func optTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return *t
}

func uuidIn(v any) ([16]byte, bool) {
	switch x := v.(type) {
	case value.UUID:
		return x, true
	case [16]byte:
		return x, true
	}
	return [16]byte{}, false
}

func uuidsOut(ids [][16]byte) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = value.UUID(id)
	}
	return out
}

func strings_(l []any) []string {
	out := make([]string, 0, len(l))
	for _, x := range l {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func cursorIn(v any) string {
	switch c := v.(type) {
	case []byte:
		return string(c)
	case string:
		return c
	}
	return ""
}

func cursorOut(s string) any {
	if s == "" {
		return nil
	}
	return []byte(s)
}

func millis(v uint64) time.Duration { return time.Duration(min(v, 1<<40)) * time.Millisecond }

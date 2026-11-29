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
	"sort"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/blobs"
	"github.com/aiviarium/rookery/platform/connections"
	"github.com/aiviarium/rookery/platform/data"
	"github.com/aiviarium/rookery/platform/documents"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/internal/codes"
	"github.com/aiviarium/rookery/platform/internal/sval"
	"github.com/aiviarium/rookery/platform/rawsql"
	"github.com/aiviarium/rookery/platform/schedules"
	"github.com/aiviarium/rookery/platform/secrets"
	"github.com/aiviarium/rookery/platform/settings"
)

// Deps is what the facets use.
type Deps struct {
	Platform api.Facilities
	// Caller says who a call acts for.
	Caller func(ctx context.Context, call *session.ServerCall) api.Actor
	Log    *slog.Logger

	// The platform's parts beyond the facilities (phase 5b). A facet
	// whose part is nil is not built, so a server or a test can publish
	// a subset. Each part's owner adds its field on its own line here.
	// Data serves rookery.data (Rows, Live) and rookery.spaces.
	Data *data.Data
	// Entities, Schedules and SQL serve rookery.entities,
	// rookery.schedules and the Sql service of rookery.data (SqlHandlers).
	Entities  *entities.Entities
	Schedules *schedules.Schedules
	SQL       *rawsql.SQL
	// Settings, Secrets, Connections and Blobs serve rookery.settings,
	// rookery.secrets, rookery.connections and rookery.blobs.
	Settings    *settings.Settings
	Secrets     *secrets.Secrets
	Connections *connections.Connections
	Blobs       *blobs.Blobs
	// 5b-documents
	// Documents serves rookery.documents.
	Documents *documents.Documents
	// 5b-plugins
}

// Names of the facilities' facets Build always makes, in its order.
var Names = []string{"rookery.access", "rookery.audit", "rookery.events", "rookery.jobs", "rookery.notify",
	"rookery.storage", "rookery.topics", "rookery.users"}

// part is a facet of a platform part, built when its part is there.
type part struct {
	name  string
	build func(Deps) (*node.Facet, error) // nil, nil when its part is absent
}

// parts are registered by the files that define them, from init.
var parts []part

// register adds a part's facet. build returns nil, nil when the part it
// needs is not in Deps.
func register(name string, build func(Deps) (*node.Facet, error)) {
	for _, p := range parts {
		if p.name == name {
			panic("facets: " + name + " is registered twice")
		}
	}
	parts = append(parts, part{name, build})
	sort.Slice(parts, func(i, j int) bool { return parts[i].name < parts[j].name })
}

// Build makes the facets. It is called once per published node, and
// starts nothing.
func Build(d Deps) ([]*node.Facet, error) {
	if d.Platform == nil || d.Caller == nil {
		return nil, errors.New("facets: a platform and a caller are required")
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	builders := []func(Deps) (*node.Facet, error){buildAccess, buildAudit, buildEvents, buildJobs, buildNotify,
		buildStorage, buildTopics, buildUsers}
	out := make([]*node.Facet, 0, len(builders)+len(parts))
	for _, b := range builders {
		f, err := b(d)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	for _, p := range parts {
		f, err := p.build(d)
		if err != nil {
			return nil, fmt.Errorf("facet %s: %w", p.name, err)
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
}

func (b base) bind(def *interfaces.Def, name string, hs map[string]handler) (*node.Facet, error) {
	m := make(map[string]session.Handler, len(hs))
	for n, h := range hs {
		m[n] = session.HandlerFunc(func(ctx context.Context, call *session.ServerCall) (any, error) {
			who, err := b.who(ctx, call)
			if err != nil {
				return nil, wire(err)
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
	case strings.HasPrefix(a.Principal, "node:"):
	default:
		return caller{}, session.Errorf(status.Unauthenticated, "the call names no principal")
	}
	if a.ForPlugin() {
		// A plugin acting for a person is never an administrator, even
		// for one who is: it reaches what the person may, in its own
		// namespace.
		return caller{Actor: a}, nil
	}
	admin, err := b.d.Platform.Users().IsAdmin(ctx, a.Principal)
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
func (b base) valueOut(v api.Value) value.Union {
	u := func(variant string, x any) value.Union { return b.t.MustUnion("Value", variant, x) }
	switch x := v.(type) {
	case nil:
		return u("null", nil)
	case bool:
		return u("bool", x)
	case int:
		return u("int", int64(x))
	case int32:
		return u("int", int64(x))
	case int64:
		return u("int", x)
	case uint64:
		if x <= 1<<63-1 {
			return u("int", int64(x))
		}
		return u("float", float64(x))
	case float32:
		return u("float", float64(x))
	case float64:
		return u("float", x)
	case string:
		return u("text", x)
	case []byte:
		return u("bytes", x)
	case time.Time:
		return u("time", x)
	case api.UUID:
		return u("uuid", value.UUID(x))
	case [16]byte:
		return u("uuid", value.UUID(x))
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = b.valueOut(e)
		}
		return u("list", l)
	case map[string]any:
		return u("map", b.valuesOut(x))
	}
	return u("text", fmt.Sprint(v))
}

func (b base) valuesOut(vs api.Values) map[string]any {
	m := make(map[string]any, len(vs))
	for k, e := range vs {
		m[k] = b.valueOut(e)
	}
	return m
}

// valueIn reads the core type Value.
func (b base) valueIn(v any) (api.Value, error) {
	name, x := b.t.Variant("Value", v)
	switch name {
	case "null":
		return nil, nil
	case "bool", "text", "bytes":
		return x, nil
	case "int":
		return x.(int64), nil
	case "float":
		return x.(float64), nil
	case "time":
		t, _ := x.(cbor.Time)
		return t.Time().UTC(), nil
	case "uuid":
		id, _ := x.(value.UUID)
		return api.UUID(id), nil
	case "list":
		l, _ := x.([]any)
		out := make([]any, len(l))
		for i, e := range l {
			var err error
			if out[i], err = b.valueIn(e); err != nil {
				return nil, err
			}
		}
		return out, nil
	case "map":
		m, err := b.valuesIn(x)
		return m, err
	}
	return nil, invalid("a value of a kind this side does not know")
}

// valuesIn reads the core type ValueMap.
func (b base) valuesIn(v any) (api.Values, error) {
	out := api.Values{}
	var err error
	switch m := v.(type) {
	case cbor.Map:
		for _, p := range m {
			k, ok := p.Key.(string)
			if !ok {
				return nil, invalid("a value map's keys are strings")
			}
			if out[k], err = b.valueIn(p.Value); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for k, x := range m {
			if out[k], err = b.valueIn(x); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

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

func (b base) progressIn(v any) (*api.Progress, error) {
	if v == nil {
		return nil, nil
	}
	m, err := b.t.Fields("Progress", v)
	if err != nil {
		return nil, err
	}
	return &api.Progress{Done: sval.Uint(m, "done"), Total: sval.Uint(m, "total"), Note: sval.String(m, "note")}, nil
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

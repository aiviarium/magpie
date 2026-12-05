// Package facets serves the platform's facilities as Magpie's facets on
// node magpie: magpie.jobs, magpie.topics, magpie.events,
// magpie.notify, magpie.storage, magpie.audit, magpie.users and
// magpie.access, each implementing its interface of the same name.
//
// Who may do what:
//
//   - Magpie itself (node:magpie) and the local socket hold every level.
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
	"slices"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/apps"
	"github.com/aiviarium/magpie/blobs"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/documents"
	"github.com/aiviarium/magpie/entities"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/internal/codes"
	"github.com/aiviarium/magpie/issues"
	"github.com/aiviarium/magpie/messages"
	"github.com/aiviarium/magpie/settings"
	"github.com/aiviarium/magpie/signin"
	"github.com/aiviarium/magpie/sources"
)

// Deps is what the facets use.
type Deps struct {
	Platform api.Facilities
	// Caller says who a call acts for.
	Caller func(ctx context.Context, call *session.ServerCall) api.Actor
	Log    *slog.Logger

	// The platform's parts beyond the facilities. A facet whose part is
	// nil is not built, so a server or a test can publish a subset.
	// Apps serves magpie.apps.
	Apps *apps.Apps
	// Data serves magpie.data (Rows, Live) and magpie.spaces.
	Data data.Storage
	// Entities serves magpie.entities.
	Entities *entities.Entities
	// Settings and Blobs serve magpie.settings and magpie.blobs.
	Settings *settings.Settings
	Blobs    *blobs.Blobs
	// Documents serves magpie.documents.
	Documents *documents.Documents
	// Issues serves magpie.issues.
	Issues *issues.Issues
	// Messages serves magpie.messages.
	Messages *messages.Messages
	// Sources serves magpie.sources.
	Sources *sources.Sources
	// Accounts serves magpie.accounts: Magpie's own sign-in, while it is
	// on.
	Accounts *signin.Issuer
	// Server serves magpie.server.
	Server *Server
	// AdminGroups are the hub's groups whose members administer Magpie
	// (server.json's access.admins), beside the built-in admins group and
	// the issuer's admin group.
	AdminGroups []string
	// IssuerID is the identity provider's ID at the hub, which qualifies
	// its people's principals: user:<subject>@<IssuerID>.
	IssuerID string

	people *people
}

// Names of the facilities' facets Build always makes, in its order.
var Names = []string{"magpie.access", "magpie.audit", "magpie.directory", "magpie.events", "magpie.jobs", "magpie.notify",
	"magpie.secrets", "magpie.storage", "magpie.topics", "magpie.users"}

// builders make every facet, by name. The facilities' are always made; a
// part's builder returns nil, nil when its part is not in Deps.
var builders = []struct {
	name  string
	build func(Deps) (*node.Facet, error)
}{
	{"magpie.access", buildAccess},
	{"magpie.accounts", buildAccounts},
	{"magpie.apps", buildApps},
	{"magpie.audit", buildAudit},
	{"magpie.blobs", buildBlobs},
	{"magpie.data", buildData},
	{"magpie.directory", buildDirectory},
	{"magpie.documents", buildDocuments},
	{"magpie.entities", buildEntities},
	{"magpie.events", buildEvents},
	{"magpie.issues", buildIssues},
	{"magpie.messages", buildMessages},
	{"magpie.sources", buildSources},
	{"magpie.jobs", buildJobs},
	{"magpie.notify", buildNotify},
	{"magpie.secrets", buildSecrets},
	{"magpie.server", buildServer},
	{"magpie.settings", buildSettings},
	{"magpie.spaces", buildSpaces},
	{"magpie.storage", buildStorage},
	{"magpie.topics", buildTopics},
	{"magpie.users", buildUsers},
}

// Build makes the facets. It starts nothing.
func Build(d Deps) ([]*node.Facet, error) {
	if d.Platform == nil || d.Caller == nil {
		return nil, errors.New("facets: a platform and a caller are required")
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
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
	"magpie.users/Users.search":           true,
	"magpie.directory/Directory.lookup":   true,
	"magpie.directory/Directory.search":   true,
	"magpie.directory/Directory.avatar":   true,
	"magpie.spaces/Spaces.list":           true,
	"magpie.spaces/Spaces.get":            true,
	"magpie.settings/Settings.get":        true,
	"magpie.settings/Settings.list":       true,
	"magpie.settings/Settings.namespaces": true,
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
	switch {
	case strings.HasPrefix(a.Principal, "user:"):
		u, err := b.d.Platform.Users().Seen(ctx, a.Principal)
		if err != nil {
			return caller{}, err
		}
		if u.Disabled {
			return caller{}, session.Errorf(status.PermissionDenied, "%s is disabled", a.Principal)
		}
		b.indexPerson(ctx, u)
	case strings.HasPrefix(a.Principal, "node:"):
	default:
		if _, _, ok := api.GuestOf(a.Principal); ok {
			// The peer hub's groups mean nothing here.
			a.Groups = nil
			return caller{Actor: a, guest: true}, nil
		}
		return caller{}, session.Errorf(status.Unauthenticated, "the call names no principal")
	}
	for _, g := range a.Groups {
		if slices.Contains(b.d.AdminGroups, g) {
			return caller{Actor: a, admin: true}, nil
		}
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
	if id, ok := strings.CutPrefix(c.Principal, "node:"); ok {
		return id
	}
	return api.UserNamespace(c.Principal)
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

// audit records a call of Magpie's own at manage level.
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

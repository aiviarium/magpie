package facets

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
)

// ---- audit

type auditFacet struct{ base }

func buildAudit(d Deps) (*node.Facet, error) {
	f := &auditFacet{newBase(d, interfaces.Audit, "rookery.audit")}
	return f.bind(interfaces.Audit, "rookery.audit", map[string]handler{
		"Audit.list":   f.list,
		"Audit.follow": f.follow,
		"Audit.record": f.record,
	})
}

func (f *auditFacet) entryOut(e api.AuditEntry) value.Struct {
	return f.mustStruct("AuditEntry", map[string]any{"seq": e.Seq, "at": e.At, "actor": e.Actor, "via": opt(e.Via),
		"action": e.Action, "subject": opt(e.Subject), "details": f.valuesOut(e.Details), "outcome": f.failureOut(e.Outcome)})
}

func needAdmin(c caller) error {
	if c.admin {
		return nil
	}
	return session.Errorf(status.PermissionDenied, "only administrators may do this")
}

func (f *auditFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := f.input(call, "AuditQuery")
	if err != nil {
		return nil, err
	}
	page, err := f.d.Platform.Audit().List(ctx, api.AuditQuery{Actor: sval.String(in, "actor"), Actions: strings_(sval.List(in, "actions")),
		Subject: sval.String(in, "subject"), Since: timeIn(in["since"]), Until: timeIn(in["until"]), FailedOnly: in["failedOnly"] == true,
		Limit: int(min(sval.Uint(in, "limit"), 500)), After: cursorIn(in["after"])})
	if err != nil {
		return nil, err
	}
	es := make([]any, len(page.Entries))
	for i, e := range page.Entries {
		es[i] = f.entryOut(e)
	}
	return f.mustStruct("AuditPage", map[string]any{"entries": es, "next": cursorOut(page.Next)}), nil
}

func (f *auditFacet) follow(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := f.input(call, "AuditFollow")
	if err != nil {
		return nil, err
	}
	actions := strings_(sval.List(in, "actions"))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a := f.d.Platform.Audit()
	changed := a.Changed(ctx)
	after, ok := in["after"].(uint64)
	if !ok {
		if after, err = a.Head(ctx); err != nil {
			return nil, err
		}
	}
	for {
		for {
			es, err := a.Since(ctx, after, actions, 500)
			if err != nil {
				return nil, err
			}
			for _, e := range es {
				if err := call.Send(ctx, f.entryOut(e)); err != nil {
					return nil, err
				}
				after = e.Seq
			}
			if len(es) < 500 {
				break
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (f *auditFacet) record(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "AuditRecord")
	if err != nil {
		return nil, err
	}
	e := api.AuditEntry{Actor: c.Principal, Action: sval.String(in, "action"), Subject: sval.String(in, "subject")}
	if err := c.own("action", e.Action); err != nil {
		return nil, err
	}
	if p := sval.String(in, "onBehalfOf"); p != "" {
		// Only a node passes a person on; a person acts for themselves.
		if !c.Trusted() && !strings.HasPrefix(c.Principal, "node:") {
			return nil, session.Errorf(status.PermissionDenied, "only a node records what it did for someone")
		}
		e.Actor, e.Via = p, c.Principal
	}
	if e.Details, err = f.valuesIn(in["details"]); err != nil {
		return nil, err
	}
	if in["outcome"] != nil {
		fl, err := f.failureIn(in["outcome"])
		if err != nil {
			return nil, err
		}
		e.Outcome = &fl
	}
	return f.d.Platform.Audit().Record(ctx, e)
}

// ---- users

type usersFacet struct{ base }

func buildUsers(d Deps) (*node.Facet, error) {
	f := &usersFacet{newBase(d, interfaces.Users, "rookery.users")}
	return f.bind(interfaces.Users, "rookery.users", map[string]handler{
		"Users.me":                f.me,
		"Users.list":              f.list,
		"Users.get":               f.get,
		"Users.search":            f.search,
		"Users.setDisabled":       f.setDisabled,
		"Users.updateMe":          f.updateMe,
		"Groups.groups":           f.groups,
		"Groups.createGroup":      f.createGroup,
		"Groups.deleteGroup":      f.deleteGroup,
		"Groups.addMember":        f.addMember,
		"Groups.removeMember":     f.removeMember,
		"Groups.members":          f.members,
		"Directory.directory":     f.directory,
		"Directory.accounts":      f.accounts,
		"Directory.invite":        f.invite,
		"Directory.setActive":     f.setActive,
		"Directory.remove":        f.remove,
		"Directory.resetPassword": f.resetPassword,
	})
}

func (f *usersFacet) userOut(u api.User) value.Struct {
	return f.mustStruct("User", map[string]any{"id": value.UUID(u.ID), "principal": u.Principal, "name": u.Name,
		"email": opt(u.Email), "disabled": u.Disabled, "groups": uuidsOut(u.Groups), "createdAt": u.CreatedAt,
		"lastSeenAt": optTime(u.LastSeenAt), "login": opt(u.Login), "handle": opt(u.Handle), "pronouns": opt(u.Pronouns)})
}

func (f *usersFacet) usersOut(us []api.User) []any {
	out := make([]any, len(us))
	for i, u := range us {
		out[i] = f.userOut(u)
	}
	return out
}

func (f *usersFacet) groupOut(g api.Group) value.Struct {
	return f.mustStruct("Group", map[string]any{"id": value.UUID(g.ID), "principal": g.Principal, "name": g.Name,
		"description": opt(g.Description), "builtin": g.Builtin, "members": uint64(g.Members)})
}

// me is the calling person. Their personal space is their own id.
func (f *usersFacet) me(ctx context.Context, _ *session.ServerCall, c caller) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	u, err := f.d.Platform.Users().GetByPrincipal(ctx, person)
	if err != nil {
		return nil, err
	}
	return f.mustStruct("Me", map[string]any{"user": f.userOut(u), "admin": c.admin, "personalSpace": value.UUID(u.ID)}), nil
}

func (f *usersFacet) list(ctx context.Context, call *session.ServerCall, _ caller) (any, error) {
	in, err := f.input(call, "UserQuery")
	if err != nil {
		return nil, err
	}
	page, err := f.d.Platform.Users().List(ctx, api.UserQuery{IncludeDisabled: in["includeDisabled"] == true,
		Limit: int(min(sval.Uint(in, "limit"), 500)), After: cursorIn(in["after"])})
	if err != nil {
		return nil, err
	}
	return f.mustStruct("UserPage", map[string]any{"users": f.usersOut(page.Users), "next": cursorOut(page.Next)}), nil
}

func (f *usersFacet) idInput(call *session.ServerCall, what string) ([16]byte, error) {
	in, err := call.Input()
	if err != nil {
		return [16]byte{}, err
	}
	id, ok := uuidIn(in)
	if !ok {
		return id, invalid("a %s id is a UUID", what)
	}
	return id, nil
}

func (f *usersFacet) notFound(what string, id [16]byte, err error) error {
	if errors.Is(err, api.ErrNotFound) {
		return f.t.NotFound(what, hex.EncodeToString(id[:]))
	}
	return err
}

func (f *usersFacet) get(ctx context.Context, call *session.ServerCall, _ caller) (any, error) {
	id, err := f.idInput(call, "person's")
	if err != nil {
		return nil, err
	}
	u, err := f.d.Platform.Users().Get(ctx, id)
	if err != nil {
		return nil, f.notFound("person", id, err)
	}
	return f.userOut(u), nil
}

func (f *usersFacet) search(ctx context.Context, call *session.ServerCall, _ caller) (any, error) {
	in, err := f.input(call, "UserSearch")
	if err != nil {
		return nil, err
	}
	us, err := f.d.Platform.Users().Search(ctx, sval.String(in, "text"), int(min(sval.Uint(in, "limit"), 100)))
	if err != nil {
		return nil, err
	}
	return f.usersOut(us), nil
}

// updateMe changes the calling person's own handle or pronouns.
func (f *usersFacet) updateMe(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	person, err := c.person()
	if err != nil {
		return nil, err
	}
	in, err := f.input(call, "ProfileUpdate")
	if err != nil {
		return nil, err
	}
	u, err := f.d.Platform.Users().GetByPrincipal(ctx, person)
	if err != nil {
		return nil, err
	}
	var ch api.ProfileChange
	if s, ok := in["handle"].(string); ok {
		ch.Handle = &s
	}
	if s, ok := in["pronouns"].(string); ok {
		ch.Pronouns = &s
	}
	u, err = f.d.Platform.Users().SetProfile(ctx, u.ID, ch)
	if err != nil {
		return nil, err
	}
	f.indexPerson(ctx, u)
	return f.userOut(u), nil
}

func (f *usersFacet) setDisabled(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := f.input(call, "SetDisabled")
	if err != nil {
		return nil, err
	}
	id, ok := uuidIn(in["id"])
	if !ok {
		return nil, invalid("a person's id is a UUID")
	}
	disabled := in["disabled"] == true
	u, err := f.d.Platform.Users().SetDisabled(ctx, id, disabled)
	f.audit(ctx, c, "rookery.users.setDisabled", "user://"+hex.EncodeToString(id[:]), api.Values{"disabled": disabled}, err)
	if err != nil {
		return nil, f.notFound("person", id, err)
	}
	return f.userOut(u), nil
}

func (f *usersFacet) groups(ctx context.Context, _ *session.ServerCall, _ caller) (any, error) {
	gs, err := f.d.Platform.Users().Groups(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(gs))
	for i, g := range gs {
		out[i] = f.groupOut(g)
	}
	return out, nil
}

func (f *usersFacet) createGroup(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := f.input(call, "CreateGroup")
	if err != nil {
		return nil, err
	}
	name := sval.String(in, "name")
	g, err := f.d.Platform.Users().CreateGroup(ctx, name, sval.String(in, "description"))
	f.audit(ctx, c, "rookery.users.createGroup", "group:"+name, nil, err)
	if err != nil {
		return nil, err
	}
	return f.groupOut(g), nil
}

func (f *usersFacet) deleteGroup(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	id, err := f.idInput(call, "group")
	if err != nil {
		return nil, err
	}
	err = f.d.Platform.Users().DeleteGroup(ctx, id)
	f.audit(ctx, c, "rookery.users.deleteGroup", "group://"+hex.EncodeToString(id[:]), nil, err)
	return nil, err
}

func (f *usersFacet) membership(call *session.ServerCall) (group, user [16]byte, err error) {
	in, err := f.input(call, "Membership")
	if err != nil {
		return group, user, err
	}
	g, ok1 := uuidIn(in["group"])
	u, ok2 := uuidIn(in["user"])
	if !ok1 || !ok2 {
		return g, u, invalid("a membership names a group and a person by id")
	}
	return g, u, nil
}

func (f *usersFacet) addMember(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	g, u, err := f.membership(call)
	if err != nil {
		return nil, err
	}
	err = f.d.Platform.Users().AddMember(ctx, g, u)
	f.audit(ctx, c, "rookery.users.addMember", "group://"+hex.EncodeToString(g[:]), api.Values{"user": api.UUID(u)}, err)
	return nil, err
}

func (f *usersFacet) removeMember(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	g, u, err := f.membership(call)
	if err != nil {
		return nil, err
	}
	err = f.d.Platform.Users().RemoveMember(ctx, g, u)
	f.audit(ctx, c, "rookery.users.removeMember", "group://"+hex.EncodeToString(g[:]), api.Values{"user": api.UUID(u)}, err)
	return nil, err
}

func (f *usersFacet) members(ctx context.Context, call *session.ServerCall, _ caller) (any, error) {
	id, err := f.idInput(call, "group")
	if err != nil {
		return nil, err
	}
	us, err := f.d.Platform.Users().Members(ctx, id)
	if err != nil {
		return nil, f.notFound("group", id, err)
	}
	return f.usersOut(us), nil
}

// ---- access

type accessFacet struct{ base }

func buildAccess(d Deps) (*node.Facet, error) {
	f := &accessFacet{newBase(d, interfaces.Access, "rookery.access")}
	return f.bind(interfaces.Access, "rookery.access", map[string]handler{
		"Access.grant":   f.grant,
		"Access.revoke":  f.revoke,
		"Access.grants":  f.grants,
		"Access.level":   f.level_,
		"Access.filter":  f.filter,
		"Access.levelOf": f.levelOf,
	})
}

func (f *accessFacet) grant(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "GrantRequest")
	if err != nil {
		return nil, err
	}
	g := api.ResourceGrant{Resource: sval.String(in, "resource"), Principal: sval.String(in, "principal"), CreatedBy: c.Principal}
	if g.Level, err = f.levelIn(in["level"]); err != nil {
		return nil, err
	}
	if err := f.need(ctx, c, g.Resource, api.LevelManage); err != nil {
		return nil, err
	}
	out, err := f.d.Platform.Access().Grant(ctx, g)
	f.audit(ctx, c, "rookery.access.grant", g.Resource, api.Values{"principal": g.Principal, "level": g.Level.String()}, err)
	if err != nil {
		return nil, err
	}
	return f.grantOut(out), nil
}

func (f *accessFacet) revoke(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "RevokeRequest")
	if err != nil {
		return nil, err
	}
	resource, principal := sval.String(in, "resource"), sval.String(in, "principal")
	if err := f.need(ctx, c, resource, api.LevelManage); err != nil {
		return nil, err
	}
	err = f.d.Platform.Access().Revoke(ctx, resource, principal)
	f.audit(ctx, c, "rookery.access.revoke", resource, api.Values{"principal": principal}, err)
	if errors.Is(err, api.ErrNotFound) {
		return nil, f.t.NotFound("grant", principal+" on "+resource)
	}
	return nil, err
}

func (f *accessFacet) uri(call *session.ServerCall) (string, error) {
	in, err := call.Input()
	if err != nil {
		return "", err
	}
	s, _ := in.(string)
	if s == "" {
		return "", invalid("a resource is a URI")
	}
	return s, nil
}

func (f *accessFacet) grants(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	resource, err := f.uri(call)
	if err != nil {
		return nil, err
	}
	if err := f.need(ctx, c, resource, api.LevelManage); err != nil {
		return nil, err
	}
	gs, err := f.d.Platform.Access().Grants(ctx, resource)
	if err != nil {
		return nil, err
	}
	list := func(l []api.ResourceGrant) []any {
		out := make([]any, len(l))
		for i, g := range l {
			out[i] = f.grantOut(g)
		}
		return out
	}
	return f.mustStruct("GrantList", map[string]any{"resource": resource, "owner": opt(gs.Owner),
		"grants": list(gs.Grants), "inherited": list(gs.Inherited)}), nil
}

func (f *accessFacet) held(resource string, l api.Level) value.Struct {
	return f.mustStruct("Held", map[string]any{"resource": resource, "level": f.levelOut(l)})
}

func (f *accessFacet) level_(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	resource, err := f.uri(call)
	if err != nil {
		return nil, err
	}
	l, err := f.level(ctx, c, resource)
	if err != nil {
		return nil, err
	}
	return f.held(resource, l), nil
}

func (f *accessFacet) filter(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "FilterRequest")
	if err != nil {
		return nil, err
	}
	l, err := f.levelIn(in["level"])
	if err != nil {
		return nil, err
	}
	rs := strings_(sval.List(in, "resources"))
	if len(rs) > 1000 {
		return nil, invalid("filter at most 1000 resources, not %d", len(rs))
	}
	if c.admin {
		return toAny(rs), nil
	}
	out, err := f.d.Platform.Access().Filter(ctx, c.Principal, rs, l)
	if err != nil {
		return nil, err
	}
	return toAny(out), nil
}

func (f *accessFacet) levelOf(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "LevelOfRequest")
	if err != nil {
		return nil, err
	}
	resource, principal := sval.String(in, "resource"), sval.String(in, "principal")
	if err := f.need(ctx, c, resource, api.LevelManage); err != nil {
		return nil, err
	}
	l, err := f.d.Platform.Access().Level(ctx, principal, resource)
	if err != nil {
		return nil, err
	}
	return f.held(resource, l), nil
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

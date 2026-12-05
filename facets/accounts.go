package facets

import (
	"context"
	"encoding/hex"
	"errors"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/signin"
)

// ---- accounts: Magpie's own sign-in, while it is on

type accountsFacet struct{ base }

// maxInviteHours caps how long an invite lasts.
const maxInviteHours = 30 * 24

func buildAccounts(d Deps) (*node.Facet, error) {
	if d.Accounts == nil {
		return nil, nil
	}
	f := &accountsFacet{newBase(d, interfaces.Accounts, "magpie.accounts")}
	return f.bind(interfaces.Accounts, "magpie.accounts", map[string]handler{
		"Accounts.list":        f.list,
		"Accounts.get":         f.get,
		"Accounts.invite":      f.invite,
		"Accounts.resetSignIn": f.reset,
		"Accounts.setRole":     f.setRole,
		"Accounts.setActive":   f.setActive,
		"Accounts.unlock":      f.unlock,
		"Accounts.remove":      f.remove,
		"Me.credentials":       f.credentials,
		"Me.removeCredential":  f.removeCredential,
		"Me.addCredentialLink": f.addCredentialLink,
	})
}

func (f *accountsFacet) accountOut(a signin.Account) value.Struct {
	var locked any
	if a.LockedUntil != nil && a.LockedUntil.After(time.Now()) {
		locked = *a.LockedUntil
	}
	var last any
	if a.LastSignIn != nil {
		last = *a.LastSignIn
	}
	return f.mustStruct("Account", map[string]any{"id": value.UUID(a.ID), "name": a.Name, "email": opt(a.Email),
		"role": f.t.Enum("Role." + string(a.Role)), "active": a.Active, "locked": locked, "createdAt": a.CreatedAt, "lastSignIn": last})
}

func (f *accountsFacet) invitedOut(in signin.Invited) value.Struct {
	return f.mustStruct("Invited", map[string]any{"account": f.accountOut(in.Account), "link": in.Link, "expiresAt": in.Expires})
}

func (f *accountsFacet) notFound(id [16]byte, err error) error {
	if errors.Is(err, api.ErrNotFound) {
		return f.t.NotFound("account", hex.EncodeToString(id[:]))
	}
	return err
}

func (f *accountsFacet) idIn(call *session.ServerCall) ([16]byte, error) {
	in, err := call.Input()
	if err != nil {
		return [16]byte{}, err
	}
	id, ok := uuidIn(in)
	if !ok {
		return id, invalid("an account's id is a UUID")
	}
	return id, nil
}

func (f *accountsFacet) list(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := f.input(call, "AccountQuery")
	if err != nil {
		return nil, err
	}
	as, next, err := f.d.Accounts.Accounts(ctx, signin.AccountQuery{Text: sval.String(in, "text"), IncludeInactive: in["includeInactive"] == true,
		After: cursorIn(in["after"]), Limit: int(sval.Uint(in, "limit"))})
	if err != nil {
		return nil, err
	}
	out := make([]any, len(as))
	for i, a := range as {
		out[i] = f.accountOut(a)
	}
	return f.mustStruct("AccountPage", map[string]any{"accounts": out, "next": cursorOut(next)}), nil
}

func (f *accountsFacet) get(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	id, err := f.idIn(call)
	if err != nil {
		return nil, err
	}
	a, err := f.d.Accounts.Account(ctx, id)
	if err != nil {
		return nil, f.notFound(id, err)
	}
	return f.accountOut(a), nil
}

func (f *accountsFacet) invite(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := f.input(call, "AccountInvite")
	if err != nil {
		return nil, err
	}
	hours := sval.Uint(in, "hours")
	if hours > maxInviteHours {
		return nil, invalid("an invite lasts at most %d hours", maxInviteHours)
	}
	inv, err := f.d.Accounts.Invite(ctx, signin.Invitation{Name: sval.String(in, "name"), Email: sval.String(in, "email"),
		Role: signin.Role(f.t.EnumName(in["role"])), Lifetime: time.Duration(hours) * time.Hour, By: c.Principal})
	if err != nil {
		return nil, err
	}
	return f.invitedOut(inv), nil
}

func (f *accountsFacet) reset(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	id, err := f.idIn(call)
	if err != nil {
		return nil, err
	}
	inv, err := f.d.Accounts.Reset(ctx, id, c.Principal)
	if err != nil {
		return nil, f.notFound(id, err)
	}
	return f.invitedOut(inv), nil
}

// change runs an administrator's change of one account and records it.
func (f *accountsFacet) change(ctx context.Context, c caller, action string, id [16]byte, details api.Values,
	do func() (signin.Account, error)) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	a, err := do()
	f.audit(ctx, c, "magpie.accounts."+action, "user://"+hex.EncodeToString(id[:]), details, err)
	if err != nil {
		return nil, f.notFound(id, err)
	}
	return f.accountOut(a), nil
}

func (f *accountsFacet) setRole(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "SetRole")
	if err != nil {
		return nil, err
	}
	id, _ := uuidIn(in["id"])
	role := signin.Role(f.t.EnumName(in["role"]))
	return f.change(ctx, c, "setRole", id, api.Values{"role": string(role)}, func() (signin.Account, error) {
		return f.d.Accounts.SetRole(ctx, id, role)
	})
}

func (f *accountsFacet) setActive(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	in, err := f.input(call, "SetActive")
	if err != nil {
		return nil, err
	}
	id, _ := uuidIn(in["id"])
	active := in["active"] == true
	return f.change(ctx, c, "setActive", id, api.Values{"active": active}, func() (signin.Account, error) {
		return f.d.Accounts.SetActive(ctx, id, active)
	})
}

func (f *accountsFacet) unlock(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	id, err := f.idIn(call)
	if err != nil {
		return nil, err
	}
	return f.change(ctx, c, "unlock", id, nil, func() (signin.Account, error) { return f.d.Accounts.Unlock(ctx, id) })
}

func (f *accountsFacet) remove(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	id, err := f.idIn(call)
	if err != nil {
		return nil, err
	}
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	err = f.d.Accounts.Remove(ctx, id)
	f.audit(ctx, c, "magpie.accounts.remove", "user://"+hex.EncodeToString(id[:]), nil, err)
	return nil, f.notFound(id, err)
}

// own is the caller's account.
func (f *accountsFacet) own(c caller) ([16]byte, error) {
	id, ok := f.d.Accounts.AccountOf(c.Principal)
	if !ok {
		return id, session.Errorf(status.NotFound, "%s does not sign in with Magpie's own sign-in", c.Principal)
	}
	return id, nil
}

func (f *accountsFacet) credentials(ctx context.Context, _ *session.ServerCall, c caller) (any, error) {
	id, err := f.own(c)
	if err != nil {
		return nil, err
	}
	cs, err := f.d.Accounts.Credentials(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(cs))
	for i, cr := range cs {
		var last any
		if cr.LastUsed != nil {
			last = *cr.LastUsed
		}
		out[i] = f.mustStruct("Credential", map[string]any{"id": cr.ID, "kind": f.t.Enum("CredentialKind." + cr.Kind), "name": cr.Name,
			"createdAt": cr.CreatedAt, "lastUsed": last})
	}
	return out, nil
}

func (f *accountsFacet) removeCredential(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	id, err := f.own(c)
	if err != nil {
		return nil, err
	}
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	cred, _ := in.(string)
	err = f.d.Accounts.RemoveCredential(ctx, id, cred)
	f.audit(ctx, c, "magpie.accounts.removeCredential", "user://"+hex.EncodeToString(id[:]), api.Values{"credential": cred}, err)
	if errors.Is(err, api.ErrNotFound) {
		return nil, f.t.NotFound("credential", cred)
	}
	return nil, err
}

func (f *accountsFacet) addCredentialLink(ctx context.Context, _ *session.ServerCall, c caller) (any, error) {
	id, err := f.own(c)
	if err != nil {
		return nil, err
	}
	l, err := f.d.Accounts.CredentialLink(ctx, id, c.Principal)
	if err != nil {
		return nil, f.notFound(id, err)
	}
	return f.mustStruct("CredentialLink", map[string]any{"link": l.Link, "expiresAt": l.Expires}), nil
}

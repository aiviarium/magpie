package facets

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/sparrow/go/names"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
)

// The identity provider's side of rookery.users: Directory's methods, and
// the profile a person's record takes from the provider.

// profileTimeout bounds asking the provider for a person's profile on
// their call.
const profileTimeout = 5 * time.Second

// profileRetry is how long a person whose profile could not be read waits
// before it is asked for again.
const profileRetry = 10 * time.Minute

// profiles fills in people's records from the identity provider: a record
// made from a token holds only the subject, since the hub passes on only
// the principal and groups.
type profiles struct {
	idp api.IdentityProvider
	mu  sync.Mutex
	// failed is when reading someone's profile last failed.
	failed map[string]time.Time
}

// fill records the provider's profile for a person whose record has none
// yet (no login), the first time they are seen or the next time after an
// upgrade. Failures are logged and leave the record as it is.
func (b base) fill(ctx context.Context, u api.User) api.User {
	p := b.d.profiles
	if p == nil || u.Login != "" {
		return u
	}
	p.mu.Lock()
	if at, ok := p.failed[u.Principal]; ok && time.Since(at) < profileRetry {
		p.mu.Unlock()
		return u
	}
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, profileTimeout)
	defer cancel()
	a, err := p.idp.Account(ctx, subjectOf(u.Principal))
	if err == nil {
		var nu api.User
		if nu, err = b.d.Platform.Users().Record(ctx, u.Principal, profileOf(a)); err == nil {
			return nu
		}
	}
	b.d.Log.Warn("cannot read a person's profile from the identity provider", "principal", u.Principal, "err", err)
	p.mu.Lock()
	p.failed[u.Principal] = time.Now()
	p.mu.Unlock()
	return u
}

func profileOf(a api.Account) api.Profile {
	return api.Profile{Name: a.Name, Login: a.Login, Email: a.Email}
}

// needDirectory is the provider, or Unavailable.
func (f *usersFacet) needDirectory(c caller) (api.IdentityProvider, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	if f.d.Identity == nil {
		return nil, session.Errorf(status.Unavailable, "%s", noDirectory)
	}
	return f.d.Identity, nil
}

const noDirectory = "Rookery does not manage the identity provider's accounts: it signs people in through an OIDC provider it does not set up, so add and remove people there"

func (f *usersFacet) directory(_ context.Context, _ *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	if f.d.Identity == nil {
		return f.mustStruct("Directory", map[string]any{"available": false, "reason": noDirectory}), nil
	}
	return f.mustStruct("Directory", map[string]any{"available": true, "provider": f.d.Identity.Name()}), nil
}

var accountStates = map[api.AccountState]string{api.AccountActive: "active", api.AccountInactive: "inactive",
	api.AccountInitial: "initial", api.AccountLocked: "locked"}

// accountOut is an account with Rookery's record of them, if any.
func (f *usersFacet) accountOut(ctx context.Context, a api.Account) (value.Struct, error) {
	fields := map[string]any{"subject": a.Subject, "principal": f.principalOf(a.Subject), "name": a.Name, "login": a.Login,
		"email": opt(a.Email), "state": f.t.Enum("AccountState." + accountStates[a.State]), "machine": a.Machine}
	u, err := f.d.Platform.Users().GetByPrincipal(ctx, f.principalOf(a.Subject))
	switch {
	case err == nil:
		// The record follows the provider: a name changed there shows
		// here the next time someone lists the accounts.
		if p := profileOf(a); u.Name != p.Name || u.Login != p.Login || u.Email != p.Email {
			if nu, rerr := f.d.Platform.Users().Record(ctx, u.Principal, p); rerr == nil {
				u = nu
			}
		}
		fields["user"] = f.userOut(u)
	case !errors.Is(err, api.ErrNotFound):
		return value.Struct{}, err
	}
	return f.mustStruct("Account", fields), nil
}

func (f *usersFacet) accounts(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	idp, err := f.needDirectory(c)
	if err != nil {
		return nil, err
	}
	in, err := f.input(call, "AccountQuery")
	if err != nil {
		return nil, err
	}
	as, next, err := idp.Accounts(ctx, int(min(sval.Uint(in, "limit"), 500)), cursorIn(in["after"]))
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(as))
	for _, a := range as {
		s, err := f.accountOut(ctx, a)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return f.mustStruct("AccountPage", map[string]any{"accounts": out, "next": cursorOut(next)}), nil
}

func (f *usersFacet) invite(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	idp, err := f.needDirectory(c)
	if err != nil {
		return nil, err
	}
	in, err := f.input(call, "Invite")
	if err != nil {
		return nil, err
	}
	inv := api.Invite{Email: strings.TrimSpace(sval.String(in, "email")), Name: strings.TrimSpace(sval.String(in, "name")), Mail: in["mail"] == true}
	if !strings.Contains(inv.Email, "@") || inv.Name == "" {
		return nil, invalid("an invite needs an email address and a name")
	}
	var groups [][16]byte
	for _, g := range sval.List(in, "groups") {
		id, ok := uuidIn(g)
		if !ok {
			return nil, invalid("a group's id is a UUID")
		}
		groups = append(groups, id)
	}
	// The groups are checked before anyone is added.
	if len(groups) > 0 {
		have, err := f.d.Platform.Users().Groups(ctx)
		if err != nil {
			return nil, err
		}
		known := map[[16]byte]bool{}
		for _, g := range have {
			known[g.ID] = true
		}
		for _, g := range groups {
			if !known[g] {
				return nil, f.notFound("group", g, api.ErrNotFound)
			}
		}
	}
	res, err := idp.Invite(ctx, inv)
	f.audit(ctx, c, "rookery.users.invite", f.principalOf(res.Account.Subject), api.Values{"email": inv.Email, "mail": inv.Mail}, err)
	if err != nil {
		return nil, err
	}
	u, err := f.d.Platform.Users().Record(ctx, f.principalOf(res.Account.Subject), profileOf(res.Account))
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if err := f.d.Platform.Users().AddMember(ctx, g, u.ID); err != nil {
			return nil, err
		}
	}
	acc, err := f.accountOut(ctx, res.Account)
	if err != nil {
		return nil, err
	}
	return f.mustStruct("Invited", map[string]any{"account": acc, "link": opt(res.Link)}), nil
}

// principalOf is the principal of the identity provider's account with a
// subject: user:<subject>@<issuer ID>.
func (f *usersFacet) principalOf(subject string) string {
	return names.PersonPrincipal(f.d.IssuerID, subject)
}

// subjectOf is the subject of an account's principal.
func subjectOf(principal string) string {
	sub, _ := api.PersonSubject(principal)
	return sub
}

// notSelf refuses an administrator's change to their own account, which
// would lock them out.
func (f *usersFacet) notSelf(c caller, subject, what string) error {
	if subject == "" {
		return invalid("name the account by its subject")
	}
	if c.Principal == f.principalOf(subject) {
		return session.Errorf(status.FailedPrecondition, "you cannot %s your own account; ask another administrator", what)
	}
	return nil
}

// stop disables a person's record in Rookery, which refuses the last
// administrator before anything changes at the provider.
func (f *usersFacet) stop(ctx context.Context, subject string, disabled bool) error {
	u, err := f.d.Platform.Users().GetByPrincipal(ctx, f.principalOf(subject))
	if errors.Is(err, api.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if u.Disabled == disabled {
		return nil
	}
	_, err = f.d.Platform.Users().SetDisabled(ctx, u.ID, disabled)
	return err
}

func (f *usersFacet) setActive(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	idp, err := f.needDirectory(c)
	if err != nil {
		return nil, err
	}
	in, err := f.input(call, "SetActive")
	if err != nil {
		return nil, err
	}
	subject, active := sval.String(in, "subject"), in["active"] == true
	if !active {
		if err := f.notSelf(c, subject, "deactivate"); err != nil {
			return nil, err
		}
	}
	if err := f.stop(ctx, subject, !active); err != nil {
		return nil, err
	}
	a, err := idp.SetActive(ctx, subject, active)
	f.audit(ctx, c, "rookery.users.setActive", f.principalOf(subject), api.Values{"active": active}, err)
	if err != nil {
		return nil, err
	}
	return f.accountOut(ctx, a)
}

func (f *usersFacet) remove(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	idp, err := f.needDirectory(c)
	if err != nil {
		return nil, err
	}
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	subject, _ := in.(string)
	if err := f.notSelf(c, subject, "remove"); err != nil {
		return nil, err
	}
	if err := f.stop(ctx, subject, true); err != nil {
		return nil, err
	}
	err = idp.Remove(ctx, subject)
	f.audit(ctx, c, "rookery.users.remove", f.principalOf(subject), nil, err)
	return nil, err
}

func (f *usersFacet) resetPassword(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	idp, err := f.needDirectory(c)
	if err != nil {
		return nil, err
	}
	in, err := f.input(call, "PasswordReset")
	if err != nil {
		return nil, err
	}
	subject, mail := sval.String(in, "subject"), in["mail"] == true
	if subject == "" {
		return nil, invalid("name the account by its subject")
	}
	link, err := idp.ResetPassword(ctx, subject, mail)
	f.audit(ctx, c, "rookery.users.resetPassword", f.principalOf(subject), api.Values{"mail": mail}, err)
	if err != nil {
		return nil, err
	}
	return f.mustStruct("ResetStarted", map[string]any{"link": opt(link)}), nil
}

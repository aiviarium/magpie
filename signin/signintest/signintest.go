// Package signintest checks that an implementation of signin.Storage
// behaves as Magpie's sign-in expects. The Postgres storage and the SQLite
// one run the same checks (storage.conformance.one_suite).
package signintest

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/signin"
)

// Backing makes a fresh, migrated, empty backend for one check and returns
// a function that opens another handle on it
// (storage.conformance.fresh_backend, storage.conformance.restart_checks).
type Backing func(t *testing.T) (open func() signin.Storage)

// Run runs every check of signin.Storage.
func Run(t *testing.T, backing Backing) {
	t.Run("node.accounts.invites", func(t *testing.T) { t.Parallel(); invites(t, backing(t)()) })
	t.Run("node.accounts.reset", func(t *testing.T) { t.Parallel(); reset(t, backing(t)()) })
	t.Run("node.accounts.browser_session", func(t *testing.T) { t.Parallel(); sessions(t, backing(t)()) })
	t.Run("node.accounts.standard_issuer", func(t *testing.T) { t.Parallel(); authRequests(t, backing(t)()) })
	t.Run("node.accounts.refresh_reuse", func(t *testing.T) { t.Parallel(); refresh(t, backing(t)()) })
	t.Run("node.accounts.one_client", func(t *testing.T) { t.Parallel(); devices(t, backing(t)()) })
	t.Run("node.accounts.signing_keys", func(t *testing.T) { t.Parallel(); signingKeys(t, backing(t)()) })
	t.Run("node.accounts.invites (expire)", func(t *testing.T) { t.Parallel(); expire(t, backing(t)()) })
	t.Run("node.accounts.lockout", func(t *testing.T) { t.Parallel(); lockout(t, backing(t)()) })
	t.Run("node.accounts.last_admin", func(t *testing.T) { t.Parallel(); accounts(t, backing(t)()) })
	t.Run("node.accounts.passkeys", func(t *testing.T) { t.Parallel(); passkeys(t, backing(t)()) })
	t.Run("storage.conformance.restart_checks", func(t *testing.T) { t.Parallel(); restart(t, backing(t)) })
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func is(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

func hash(s string) []byte { return []byte(s) }

func mustv[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// newAccount makes an invited account with a password and answers it.
func newAccount(t *testing.T, s signin.Storage, login string, role signin.Role) signin.Account {
	t.Helper()
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	_, err := s.CreateInvite(c, signin.NewInvite{Kind: signin.KindInvite, Name: "Ada", Email: login + "@example.test", Role: role,
		Principal: func(id [16]byte) string { return "user:" + login }, Hash: hash("invite-" + login), By: "user:root",
		Expires: now.Add(time.Hour)})
	must(t, err)
	_, a, err := s.Redeem(c, hash("invite-"+login), now, signin.Redemption{Name: "Ada", Login: login, PasswordHash: "pw-" + login})
	must(t, err)
	if !a.Active || a.Login != login {
		t.Fatalf("the redeemed account: %+v", a)
	}
	return a
}

// invites makes an account through an invite, once
// (storage.node.accounts.invites, storage.node.accounts.account_from_invite).
func invites(t *testing.T, s signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	a, err := s.CreateInvite(c, signin.NewInvite{Kind: signin.KindInvite, Name: "Ada", Email: "ada@example.test", Role: signin.Member,
		Principal: func(id [16]byte) string { return "user:ada" }, Hash: hash("inv"), By: "user:root", Expires: now.Add(time.Hour)})
	must(t, err)
	if a.Active || a.Login != "" || a.Name != "Ada" || a.Email != "ada@example.test" || a.Role != signin.Member {
		t.Fatalf("the invited account: %+v", a)
	}
	kind, got, err := s.Invite(c, hash("inv"), now)
	must(t, err)
	if kind != signin.KindInvite || got.ID != a.ID {
		t.Fatalf("the invite: %v %+v", kind, got)
	}
	// An expired invite is not there.
	_, _, err = s.Invite(c, hash("inv"), now.Add(2*time.Hour))
	is(t, err, signin.ErrNotFound, "an expired invite")
	kind, got, err = s.Redeem(c, hash("inv"), now, signin.Redemption{Name: "Ada Lovelace", Login: "ada", PasswordHash: "pw"})
	must(t, err)
	if kind != signin.KindInvite || !got.Active || got.Login != "ada" || got.Name != "Ada Lovelace" {
		t.Fatalf("the redeemed account: %v %+v", kind, got)
	}
	// The invite is used once.
	_, _, err = s.Redeem(c, hash("inv"), now, signin.Redemption{Name: "x", Login: "x"})
	is(t, err, signin.ErrNotFound, "an invite used again")
	// The login signs in, with its password hash.
	byLogin, pw, err := s.AccountByLogin(c, "ada")
	must(t, err)
	if byLogin.ID != got.ID || pw != "pw" {
		t.Fatalf("by login: %+v %q", byLogin, pw)
	}
	if byLogin, pw, err = s.AccountByLogin(c, "ada@example.test"); err != nil || byLogin.ID != got.ID || pw != "pw" {
		t.Fatalf("by e-mail: %+v %q %v", byLogin, pw, err)
	}
	if taken, err := s.LoginTaken(c, "ada", [16]byte{}); err != nil || !taken {
		t.Fatalf("the taken login: %v %v", taken, err)
	}
	if taken, err := s.LoginTaken(c, "ada", got.ID); err != nil || taken {
		t.Fatalf("its own login: %v %v", taken, err)
	}
	// Another account may not take the login.
	_, err = s.CreateInvite(c, signin.NewInvite{Kind: signin.KindInvite, Role: signin.Member, Principal: func(id [16]byte) string { return "user:bob" },
		Hash: hash("bob"), By: "user:root", Expires: now.Add(time.Hour)})
	must(t, err)
	_, _, err = s.Redeem(c, hash("bob"), now, signin.Redemption{Name: "Bob", Login: "ada", PasswordHash: "pw"})
	is(t, err, signin.ErrTaken, "a taken login")
}

// reset replaces an account's credentials and ends its sessions
// (storage.node.accounts.reset).
func reset(t *testing.T, s signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	a := newAccount(t, s, "ada", signin.Member)
	must(t, s.CreateSession(c, hash("session"), a.ID, now, now.Add(time.Hour)))
	must(t, s.CreateRefresh(c, signin.RefreshToken{Hash: hash("refresh"), Family: [16]byte{1}, Account: a.ID, ClientID: "app", Scopes: []string{}, AMR: []string{},
		CreatedAt: now, Expires: now.Add(time.Hour)}, nil))
	_, err := s.CreateInvite(c, signin.NewInvite{Kind: signin.KindReset, Account: a.ID, Hash: hash("reset"), By: "user:root", Expires: now.Add(time.Hour)})
	must(t, err)
	_, got, err := s.Redeem(c, hash("reset"), now, signin.Redemption{Name: "Ada", Login: "ada", PasswordHash: "new-pw"})
	must(t, err)
	if got.ID != a.ID {
		t.Fatalf("the reset account: %+v", got)
	}
	// The old session and refresh token are gone.
	_, err = s.Session(c, hash("session"), now, time.Hour)
	is(t, err, signin.ErrNotFound, "a session ended by a reset")
	_, err = s.Refresh(c, hash("refresh"), now)
	is(t, err, signin.ErrNotFound, "a refresh token ended by a reset")
	// The new credential is the one there is.
	creds, err := s.Credentials(c, a.ID)
	must(t, err)
	if len(creds) != 1 || creds[0].Kind != "password" {
		t.Fatalf("the credentials after a reset: %+v", creds)
	}
	byLogin, pw, err := s.AccountByLogin(c, "ada")
	must(t, err)
	if byLogin.ID != a.ID || pw != "new-pw" {
		t.Fatalf("the new password: %q %v", pw, err)
	}
}

// sessions keeps, reads, marks seen and ends browser sessions
// (storage.node.accounts.browser_session).
func sessions(t *testing.T, s signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	a := newAccount(t, s, "ada", signin.Member)
	must(t, s.CreateSession(c, hash("session"), a.ID, now, now.Add(time.Hour)))
	got, err := s.Session(c, hash("session"), now.Add(10*time.Minute), 30*time.Minute)
	must(t, err)
	if got.ID != a.ID {
		t.Fatalf("the session's account: %+v", got)
	}
	// Idle for longer than the idle time ends it.
	_, err = s.Session(c, hash("session"), now.Add(2*time.Hour), 30*time.Minute)
	is(t, err, signin.ErrNotFound, "an idle session")
	// So does its expiry.
	must(t, s.CreateSession(c, hash("short"), a.ID, now, now.Add(5*time.Minute)))
	_, err = s.Session(c, hash("short"), now.Add(10*time.Minute), 30*time.Minute)
	is(t, err, signin.ErrNotFound, "an expired session")
	must(t, s.DeleteSession(c, hash("session")))
	_, err = s.Session(c, hash("session"), now, time.Hour)
	is(t, err, signin.ErrNotFound, "a deleted session")
	// A disabled or inactive account's sessions are not sessions.
	b := newAccount(t, s, "bob", signin.Member)
	must(t, s.CreateSession(c, hash("bob"), b.ID, now, now.Add(time.Hour)))
	mustv[signin.Account](t)(s.SetActive(c, b.ID, false))
	_, err = s.Session(c, hash("bob"), now, time.Hour)
	is(t, err, signin.ErrNotFound, "an inactive account's session")
}

// authRequests keeps authorization requests and finds them by id and code
// (storage.node.accounts.standard_issuer).
func authRequests(t *testing.T, s signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	a := newAccount(t, s, "ada", signin.Member)
	id := [16]byte{7}
	must(t, s.SaveAuthRequest(c, id, []byte(`{"client_id":"app"}`), now.Add(time.Hour)))
	r, err := s.AuthRequest(c, id, now)
	must(t, err)
	if r.ID != id || !strings.Contains(string(r.Request), `"client_id"`) || r.Account != nil {
		t.Fatalf("the request: %+v", r)
	}
	must(t, s.CompleteAuthRequest(c, id, a.ID, now, []string{"pwd"}))
	r, err = s.AuthRequest(c, id, now)
	must(t, err)
	if r.Account == nil || *r.Account != a.ID || len(r.AMR) != 1 || r.AuthTime == nil {
		t.Fatalf("the completed request: %+v", r)
	}
	must(t, s.SetAuthCode(c, id, hash("code")))
	r, err = s.AuthRequestByCode(c, hash("code"), now)
	must(t, err)
	if r.ID != id {
		t.Fatalf("by code: %+v", r)
	}
	_, err = s.AuthRequest(c, id, now.Add(2*time.Hour))
	is(t, err, signin.ErrNotFound, "an expired request")
	must(t, s.DeleteAuthRequest(c, id))
	_, err = s.AuthRequest(c, id, now)
	is(t, err, signin.ErrNotFound, "a deleted request")
	// A code cannot be set before someone signed in.
	other := [16]byte{8}
	must(t, s.SaveAuthRequest(c, other, []byte(`{}`), now.Add(time.Hour)))
	is(t, s.SetAuthCode(c, other, hash("code2")), signin.ErrNotFound, "a code on an unsigned request")
}

// refresh keeps refresh tokens, and reusing one revokes its family
// (storage.node.accounts.refresh_reuse).
func refresh(t *testing.T, s signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	a := newAccount(t, s, "ada", signin.Member)
	family := [16]byte{9}
	first := signin.RefreshToken{Hash: hash("first"), Family: family, Account: a.ID, ClientID: "app", Scopes: []string{"openid"},
		AMR: []string{"pwd"}, AuthTime: now, CreatedAt: now, Expires: now.Add(time.Hour)}
	must(t, s.CreateRefresh(c, first, nil))
	got, err := s.Refresh(c, hash("first"), now.Add(time.Minute))
	must(t, err)
	if got.Family != family || got.Account != a.ID || got.ClientID != "app" || len(got.Scopes) != 1 {
		t.Fatalf("the refresh token: %+v", got)
	}
	second := first
	second.Hash, second.CreatedAt = hash("second"), now.Add(time.Minute)
	must(t, s.CreateRefresh(c, second, hash("first")))
	// The first was replaced: using it again revokes the family.
	_, err = s.Refresh(c, hash("first"), now.Add(2*time.Minute))
	is(t, err, signin.ErrReused, "a replaced refresh token")
	_, err = s.Refresh(c, hash("second"), now.Add(2*time.Minute))
	is(t, err, signin.ErrNotFound, "a family revoked after reuse")
	// An expired token is not there.
	third := first
	third.Hash, third.Family = hash("third"), [16]byte{10}
	must(t, s.CreateRefresh(c, third, nil))
	_, err = s.Refresh(c, hash("third"), now.Add(2*time.Hour))
	is(t, err, signin.ErrNotFound, "an expired refresh token")
}

// devices keeps device authorizations, their polling interval and their
// approval (storage.node.accounts.standard_issuer).
func devices(t *testing.T, s signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	a := newAccount(t, s, "ada", signin.Member)
	must(t, s.SaveDevice(c, "app", hash("device"), "ABCD-EFGH", now.Add(time.Hour), []string{"openid"}))
	is(t, s.SaveDevice(c, "app", hash("other"), "ABCD-EFGH", now.Add(time.Hour), []string{}), signin.ErrTaken, "a taken user code")
	d, err := s.PollDevice(c, "app", hash("device"), now, 5*time.Second)
	must(t, err)
	if d.ClientID != "app" || len(d.Scopes) != 1 || d.Account != nil || d.TooSoon {
		t.Fatalf("the first poll: %+v", d)
	}
	d, err = s.PollDevice(c, "app", hash("device"), now.Add(time.Second), 5*time.Second)
	must(t, err)
	if !d.TooSoon {
		t.Fatalf("a poll too soon: %+v", d)
	}
	byCode, err := s.DeviceByUserCode(c, "ABCD-EFGH", now)
	must(t, err)
	if byCode.ClientID != "app" {
		t.Fatalf("by user code: %+v", byCode)
	}
	must(t, s.CompleteDevice(c, "ABCD-EFGH", a.ID, now, false))
	d, err = s.PollDevice(c, "app", hash("device"), now.Add(10*time.Second), 5*time.Second)
	must(t, err)
	if d.Account == nil || *d.Account != a.ID || d.AuthTime == nil {
		t.Fatalf("the approved device: %+v", d)
	}
	_, err = s.DeviceByUserCode(c, "ABCD-EFGH", now)
	is(t, err, signin.ErrNotFound, "an approved device's user code")
	// A denied one says so.
	must(t, s.SaveDevice(c, "app", hash("denied"), "IJKL-MNOP", now.Add(time.Hour), []string{}))
	must(t, s.CompleteDevice(c, "IJKL-MNOP", a.ID, now, true))
	d, err = s.PollDevice(c, "app", hash("denied"), now, 5*time.Second)
	must(t, err)
	if !d.Denied || d.Account != nil {
		t.Fatalf("the denied device: %+v", d)
	}
}

// signingKeys keeps signing keys newest first and retires old ones
// (storage.node.accounts.signing_keys).
func signingKeys(t *testing.T, s signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	if ks, err := s.SigningKeys(c); err != nil || len(ks) != 0 {
		t.Fatalf("a fresh backend: %v %v", ks, err)
	}
	for i, id := range []string{"a", "b", "c"} {
		must(t, s.AddSigningKey(c, signin.SigningKey{ID: id, Sealed: []byte{byte(i)}, CreatedAt: now.Add(time.Duration(i) * time.Hour)}, now))
	}
	ks, err := s.SigningKeys(c)
	must(t, err)
	if len(ks) != 3 || ks[0].ID != "c" || ks[2].ID != "a" {
		t.Fatalf("the keys: %+v", ks)
	}
	// A key whose successor came before retire drops the ones before it.
	must(t, s.AddSigningKey(c, signin.SigningKey{ID: "d", Sealed: []byte{3}, CreatedAt: now.Add(3 * time.Hour)}, now.Add(150*time.Minute)))
	ks, err = s.SigningKeys(c)
	must(t, err)
	if len(ks) != 2 || ks[0].ID != "d" || ks[1].ID != "c" {
		t.Fatalf("the keys after retiring: %+v", ks)
	}
}

// expire drops what has expired and keeps an invited account
// (storage.node.accounts.invites).
func expire(t *testing.T, s signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	a := newAccount(t, s, "ada", signin.Member)
	must(t, s.CreateSession(c, hash("gone"), a.ID, now, now.Add(-time.Minute)))
	must(t, s.CreateSession(c, hash("kept"), a.ID, now, now.Add(time.Hour)))
	invited, err := s.CreateInvite(c, signin.NewInvite{Kind: signin.KindInvite, Role: signin.Member, Principal: func(id [16]byte) string { return "user:new" },
		Hash: hash("late"), By: "user:root", Expires: now.Add(-time.Minute)})
	must(t, err)
	must(t, s.Expire(c, now))
	_, err = s.Session(c, hash("gone"), now, time.Hour)
	is(t, err, signin.ErrNotFound, "an expired session")
	if _, err := s.Session(c, hash("kept"), now, time.Hour); err != nil {
		t.Fatalf("the session that has not expired: %v", err)
	}
	if _, err := s.Account(c, invited.ID); err != nil {
		t.Fatalf("the invited account went: %v", err)
	}
	_, _, err = s.Invite(c, hash("late"), now)
	is(t, err, signin.ErrNotFound, "the expired invite")
}

// lockout records failed passwords and pauses, and clears them
// (storage.node.accounts.lockout).
func lockout(t *testing.T, s signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	a := newAccount(t, s, "ada", signin.Member)
	until := now.Add(15 * time.Minute)
	must(t, s.SetFailures(c, a.ID, 5, &until))
	got, err := s.Account(c, a.ID)
	must(t, err)
	if got.Failures != 5 || got.LockedUntil == nil || !got.LockedUntil.Equal(until) {
		t.Fatalf("the pause: %+v", got)
	}
	must(t, s.SignedIn(c, a.ID, now))
	got, err = s.Account(c, a.ID)
	must(t, err)
	if got.Failures != 0 || got.LockedUntil != nil || got.LastSignIn == nil || !got.LastSignIn.Equal(now) {
		t.Fatalf("after signing in: %+v", got)
	}
	must(t, s.SetFailures(c, a.ID, 3, &until))
	mustv[signin.Account](t)(s.Unlock(c, a.ID))
	got, err = s.Account(c, a.ID)
	must(t, err)
	if got.Failures != 0 || got.LockedUntil != nil {
		t.Fatalf("after unlocking: %+v", got)
	}
}

// accounts lists accounts, changes their role and activation, and keeps
// the last administrator and the last credential
// (storage.node.accounts.last_admin, storage.node.accounts.last_credential,
// storage.node.accounts.remove_keeps_record).
func accounts(t *testing.T, s signin.Storage) {
	c := ctx(t)
	a := newAccount(t, s, "ada", signin.Admin)
	b := newAccount(t, s, "bob", signin.Member)
	list, next, err := s.Accounts(c, signin.AccountQuery{})
	must(t, err)
	if len(list) != 2 || next != "" || list[0].ID == list[1].ID {
		t.Fatalf("the accounts: %+v %q", list, next)
	}
	list, next, err = s.Accounts(c, signin.AccountQuery{Limit: 1, Text: "bo"})
	must(t, err)
	if len(list) != 1 || list[0].ID != b.ID || next != "" {
		t.Fatalf("a search: %+v %q", list, next)
	}
	page, cursor, err := s.Accounts(c, signin.AccountQuery{Limit: 1})
	must(t, err)
	if len(page) != 1 || cursor == "" {
		t.Fatalf("a page: %+v %q", page, cursor)
	}
	more, _, err := s.Accounts(c, signin.AccountQuery{Limit: 1, After: cursor})
	must(t, err)
	if len(more) != 1 || more[0].ID == page[0].ID {
		t.Fatalf("the next page: %+v", more)
	}
	// ada is the last administrator and stays one.
	_, err = s.SetRole(c, a.ID, signin.Member)
	is(t, err, api.ErrPrecondition, "demoting the last administrator")
	_, err = s.SetActive(c, a.ID, false)
	is(t, err, api.ErrPrecondition, "stopping the last administrator")
	// bob may become one.
	if got, err := s.SetRole(c, b.ID, signin.Admin); err != nil || got.Role != signin.Admin {
		t.Fatalf("promoting bob: %+v %v", got, err)
	}
	if got, err := s.SetActive(c, a.ID, false); err != nil || got.Active {
		t.Fatalf("stopping ada, now that bob is one: %+v %v", got, err)
	}
	// Activation needs a credential: an invited account has none.
	invited, err := s.CreateInvite(c, signin.NewInvite{Kind: signin.KindInvite, Role: signin.Member, Principal: func(id [16]byte) string { return "user:new" },
		Hash: hash("inv"), By: "user:root", Expires: time.Now().Add(time.Hour)})
	must(t, err)
	_, err = s.SetActive(c, invited.ID, true)
	is(t, err, api.ErrPrecondition, "activating an account with no credential")
	// The last credential stays.
	err = s.RemoveCredential(c, b.ID, signin.PasswordID)
	is(t, err, api.ErrPrecondition, "removing the last credential")
	if err := s.RemoveCredential(c, b.ID, "nosuch"); !errors.Is(err, signin.ErrNotFound) {
		t.Fatalf("removing a missing credential: %v", err)
	}
	// Removing an account keeps its user record, disabled. Ada is active
	// again first, so bob is not the last administrator.
	mustv[signin.Account](t)(s.SetActive(c, a.ID, true))
	must(t, s.Remove(c, b.ID))
	_, err = s.Account(c, b.ID)
	is(t, err, signin.ErrNotFound, "a removed account")
	err = s.Remove(c, b.ID)
	is(t, err, signin.ErrNotFound, "an account removed twice")
}

// passkeys keeps passkeys and records their use
// (storage.node.accounts.passkeys).
func passkeys(t *testing.T, s signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	invited, err := s.CreateInvite(c, signin.NewInvite{Kind: signin.KindInvite, Name: "Ada", Role: signin.Member,
		Principal: func(id [16]byte) string { return "user:ada" }, Hash: hash("inv"), By: "user:root", Expires: now.Add(time.Hour)})
	must(t, err)
	cred := webauthn.Credential{ID: []byte("credential-one"), PublicKey: []byte("key")}
	_, a, err := s.Redeem(c, hash("inv"), now, signin.Redemption{Name: "Ada", Login: "ada", Passkey: &signin.Passkey{ID: []byte("credential-one"), Name: "Laptop", Credential: cred}})
	must(t, err)
	if a.ID != invited.ID {
		t.Fatalf("the account: %+v", a)
	}
	ps, err := s.Passkeys(c, a.ID)
	must(t, err)
	if len(ps) != 1 || ps[0].Name != "Laptop" || !bytes.Equal(ps[0].ID, []byte("credential-one")) {
		t.Fatalf("the passkeys: %+v", ps)
	}
	// Using it records the sign-in and the passkey's use.
	cred.Authenticator.SignCount = 4
	must(t, s.UsePasskey(c, a.ID, cred, now))
	ps, err = s.Passkeys(c, a.ID)
	must(t, err)
	if ps[0].LastUsed == nil || ps[0].Credential.Authenticator.SignCount != 4 {
		t.Fatalf("after using the passkey: %+v", ps[0])
	}
	creds, err := s.Credentials(c, a.ID)
	must(t, err)
	if len(creds) != 1 || creds[0].Kind != "passkey" || creds[0].Name != "Laptop" {
		t.Fatalf("the credentials: %+v", creds)
	}
	// A second way to sign in lets the first go.
	mustv[signin.Account](t)(s.CreateInvite(c, signin.NewInvite{Kind: signin.KindCredential, Account: a.ID, Hash: hash("more"),
		By: "user:root", Expires: now.Add(time.Hour)}))
	must(t, s.CreateSession(c, hash("session"), a.ID, now, now.Add(time.Hour)))
	_, _, err = s.Redeem(c, hash("more"), now, signin.Redemption{Passkey: &signin.Passkey{ID: []byte("credential-two"), Name: "Phone", Credential: webauthn.Credential{ID: []byte("credential-two")}}})
	must(t, err)
	must(t, s.RemoveCredential(c, a.ID, creds[0].ID))
	ps, err = s.Passkeys(c, a.ID)
	must(t, err)
	if len(ps) != 1 || ps[0].Name != "Phone" {
		t.Fatalf("after adding and removing: %+v", ps)
	}
}

// restart keeps the accounts when the backend opens again
// (storage.conformance.restart_checks).
func restart(t *testing.T, open func() signin.Storage) {
	c := ctx(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	a, err := open().CreateInvite(c, signin.NewInvite{Kind: signin.KindInvite, Role: signin.Member, Principal: func(id [16]byte) string { return "user:ada" },
		Hash: hash("inv"), By: "user:root", Expires: now.Add(time.Hour)})
	must(t, err)
	_, _, err = open().Redeem(c, hash("inv"), now, signin.Redemption{Name: "Ada", Login: "ada", PasswordHash: "pw"})
	must(t, err)
	got, pw, err := open().AccountByLogin(c, "ada")
	must(t, err)
	if got.ID != a.ID || pw != "pw" {
		t.Fatalf("after opening again: %+v %q", got, pw)
	}
	if err := open().Ping(c); err != nil {
		t.Fatalf("the backend does not answer: %v", err)
	}
}

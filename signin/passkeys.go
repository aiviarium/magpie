package signin

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/aiviarium/magpie/api"
)

// challengeLifetime is how long a passkey ceremony may take.
const challengeLifetime = 5 * time.Minute

// newWebAuthn is the passkeys' relying party, bound to the issuer's host
// and origin; nil when the host is an IP address, which WebAuthn does not
// allow.
func newWebAuthn(issuer string) (*webauthn.WebAuthn, error) {
	u, err := url.Parse(issuer)
	if err != nil {
		return nil, err
	}
	if net.ParseIP(u.Hostname()) != nil {
		return nil, nil
	}
	t := webauthn.TimeoutConfig{Enforce: true, Timeout: challengeLifetime, TimeoutUVD: challengeLifetime}
	return webauthn.New(&webauthn.Config{
		RPID:          u.Hostname(),
		RPDisplayName: "Magpie",
		RPOrigins:     []string{issuer},
		Timeouts:      webauthn.TimeoutsConfig{Login: t, Registration: t},
	})
}

// passkeyUser is an account as go-webauthn sees it: its user handle is
// the account's id.
type passkeyUser struct {
	a     Account
	creds []webauthn.Credential
}

func (u passkeyUser) WebAuthnID() []byte { return u.a.ID[:] }
func (u passkeyUser) WebAuthnName() string {
	if u.a.Login != "" {
		return u.a.Login
	}
	return u.a.Name
}
func (u passkeyUser) WebAuthnDisplayName() string                { return u.a.Name }
func (u passkeyUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

// challenge is a passkey ceremony under way: kept on the server, bound to
// the browser's pre-session, and used once.
type challenge struct {
	data    webauthn.SessionData
	expires time.Time
	// A sign-in's authorization request or next page.
	request, next string
	// A registration's invite token and name.
	token, name string
}

type challenges struct {
	mu sync.Mutex
	m  map[string]challenge
}

func (c *challenges) put(key string, ch challenge, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]challenge{}
	}
	for k, v := range c.m {
		if now.After(v.expires) {
			delete(c.m, k)
		}
	}
	c.m[key] = ch
}

func (c *challenges) take(key string, now time.Time) (challenge, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch, ok := c.m[key]
	delete(c.m, key)
	return ch, ok && now.Before(ch.expires)
}

// challengeKey is the pre-session's key for one kind of ceremony; post
// has checked that the cookie is there.
func challengeKey(r *http.Request, kind string) string {
	c, _ := r.Cookie(csrfCookie)
	return kind + ":" + c.Value
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// jsonError answers a passkey page's script with a message for the
// person.
func jsonError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(v)
}

const passkeyFailed = "That passkey did not sign you in. Try again, or use another way to sign in."

// passkeyLoginBegin starts a sign-in with a discoverable passkey.
func (p *pages) passkeyLoginBegin(w http.ResponseWriter, r *http.Request) {
	var in struct{ ID, Next string }
	if err := readJSON(r, &in); err != nil {
		jsonError(w, http.StatusBadRequest, requestExpired)
		return
	}
	if !strings.HasPrefix(in.Next, "/device") {
		in.Next = ""
	}
	opts, data, err := p.i.webauthn.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		p.i.log.Error("starting a passkey sign-in failed", "err", err)
		jsonError(w, http.StatusInternalServerError, passkeyFailed)
		return
	}
	now := p.i.now()
	p.i.challenges.put(challengeKey(r, "login"), challenge{data: *data, expires: now.Add(challengeLifetime), request: in.ID, next: in.Next}, now)
	writeJSON(w, http.StatusOK, opts)
}

// passkeyLoginFinish checks a passkey's assertion, starts a browser
// session and answers where to go: the client, or the device page.
func (p *pages) passkeyLoginFinish(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ch, ok := p.i.challenges.take(challengeKey(r, "login"), p.i.now())
	if !ok {
		jsonError(w, http.StatusBadRequest, "This sign-in took too long. Try again.")
		return
	}
	parsed, err := protocol.ParseCredentialRequestResponseBody(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		jsonError(w, http.StatusBadRequest, passkeyFailed)
		return
	}
	var storeErr error
	user, cred, err := p.i.webauthn.ValidatePasskeyLogin(func(_, handle []byte) (webauthn.User, error) {
		if len(handle) != 16 {
			return nil, ErrNotFound
		}
		a, err := p.i.store.Account(ctx, [16]byte(handle))
		if err == nil && (!a.Active || a.Disabled) {
			err = ErrNotFound
		}
		var ps []Passkey
		if err == nil {
			ps, err = p.i.store.Passkeys(ctx, a.ID)
		}
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				storeErr = err
			}
			return nil, err
		}
		u := passkeyUser{a: a}
		for _, k := range ps {
			u.creds = append(u.creds, k.Credential)
		}
		return u, nil
	}, ch.data, parsed)
	if storeErr != nil {
		p.i.log.Error("the sign-in pages cannot reach the store", "err", storeErr)
		jsonError(w, http.StatusServiceUnavailable, "Sign-in is unavailable right now. Try again in a few minutes.")
		return
	}
	if err != nil {
		p.i.log.Info("a passkey sign-in failed", "err", err)
		p.i.audit(ctx, "", "signin.failed", "", api.Values{"method": "passkey"}, true)
		jsonError(w, http.StatusUnauthorized, passkeyFailed)
		return
	}
	a := user.(passkeyUser).a
	if cred.Authenticator.CloneWarning {
		// Synced passkeys report 0, so a count that goes backwards is
		// only worth a warning.
		p.i.log.Warn("a passkey's sign count went backwards", "account", a.Subject())
	}
	if err := p.i.store.UsePasskey(ctx, a.ID, *cred, p.i.now()); err != nil {
		p.unavailableJSON(w, err)
		return
	}
	p.i.audit(ctx, p.i.Principal(a.ID), "signin.succeeded", "user://"+a.Subject(), api.Values{"method": "passkey"}, false)
	if err := p.startSession(w, r, a); err != nil {
		p.unavailableJSON(w, err)
		return
	}
	if ch.next != "" {
		writeJSON(w, http.StatusOK, map[string]string{"location": ch.next})
		return
	}
	req, err := p.request(ctx, ch.request)
	if errors.Is(err, ErrNotFound) {
		jsonError(w, http.StatusNotFound, requestExpired)
		return
	}
	if err != nil {
		p.unavailableJSON(w, err)
		return
	}
	loc, err := p.complete(ctx, req, a, []string{"hwk", "user"})
	if err != nil {
		p.unavailableJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"location": loc})
}

func (p *pages) unavailableJSON(w http.ResponseWriter, err error) {
	p.i.log.Error("the sign-in pages cannot reach the store", "err", err)
	jsonError(w, http.StatusServiceUnavailable, "Sign-in is unavailable right now. Try again in a few minutes.")
}

// passkeyUserFor is the account an invite is for, named as the person
// asked, with the passkeys it has.
func (p *pages) passkeyUserFor(r *http.Request, token, name string) (passkeyUser, InviteKind, int, string) {
	ctx := r.Context()
	kind, a, err := p.i.store.Invite(ctx, hash(token), p.i.now())
	if errors.Is(err, ErrNotFound) {
		return passkeyUser{}, kind, http.StatusNotFound, inviteExpired
	}
	if err != nil {
		p.i.log.Error("the sign-in pages cannot reach the store", "err", err)
		return passkeyUser{}, kind, http.StatusServiceUnavailable, "Sign-in is unavailable right now. Try again in a few minutes."
	}
	if kind == KindInvite {
		a.Name, a.Login = name, strings.ToLower(name)
	}
	u := passkeyUser{a: a}
	if kind == KindCredential {
		ps, err := p.i.store.Passkeys(ctx, a.ID)
		if err != nil {
			p.i.log.Error("the sign-in pages cannot reach the store", "err", err)
			return passkeyUser{}, kind, http.StatusServiceUnavailable, "Sign-in is unavailable right now. Try again in a few minutes."
		}
		for _, k := range ps {
			u.creds = append(u.creds, k.Credential)
		}
	}
	return u, kind, 0, ""
}

// passkeyRegisterBegin starts making a passkey with an invite, a reset or
// a credential link.
func (p *pages) passkeyRegisterBegin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Token, Name string }
	if err := readJSON(r, &in); err != nil {
		jsonError(w, http.StatusBadRequest, inviteExpired)
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	u, kind, code, msg := p.passkeyUserFor(r, in.Token, in.Name)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	if kind == KindInvite {
		if n := utf8.RuneCountInString(in.Name); n == 0 || n > 100 {
			jsonError(w, http.StatusBadRequest, "Give a name of up to 100 characters.")
			return
		}
		taken, err := p.i.store.LoginTaken(r.Context(), u.a.Login, u.a.ID)
		if err != nil {
			p.unavailableJSON(w, err)
			return
		}
		if taken {
			jsonError(w, http.StatusConflict, "Someone already uses that name. Choose another.")
			return
		}
	}
	required := true
	opts, data, err := p.i.webauthn.BeginRegistration(u,
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{ResidentKey: protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: &required, UserVerification: protocol.VerificationRequired}),
		webauthn.WithConveyancePreference(protocol.PreferNoAttestation),
		webauthn.WithExclusions(webauthn.Credentials(u.creds).CredentialDescriptors()))
	if err != nil {
		p.i.log.Error("starting a passkey registration failed", "err", err)
		jsonError(w, http.StatusInternalServerError, "The passkey could not be made. Try again.")
		return
	}
	now := p.i.now()
	p.i.challenges.put(challengeKey(r, "register"), challenge{data: *data, expires: now.Add(challengeLifetime), token: in.Token, name: in.Name}, now)
	writeJSON(w, http.StatusOK, opts)
}

// passkeyRegisterFinish checks the new passkey, redeems the link with it
// and signs the browser in.
func (p *pages) passkeyRegisterFinish(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ch, ok := p.i.challenges.take(challengeKey(r, "register"), p.i.now())
	if !ok {
		jsonError(w, http.StatusBadRequest, "Making the passkey took too long. Try again.")
		return
	}
	parsed, err := protocol.ParseCredentialCreationResponseBody(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		jsonError(w, http.StatusBadRequest, "The passkey could not be made. Try again.")
		return
	}
	u, kind, code, msg := p.passkeyUserFor(r, ch.token, ch.name)
	if code != 0 {
		jsonError(w, code, msg)
		return
	}
	cred, err := p.i.webauthn.CreateCredential(u, ch.data, parsed)
	if err != nil {
		p.i.log.Info("a passkey registration failed", "err", err)
		jsonError(w, http.StatusBadRequest, "The passkey could not be made. Try again.")
		return
	}
	red := Redemption{Name: u.a.Name, Login: u.a.Login, Passkey: &Passkey{ID: cred.ID, Name: "Passkey", Credential: *cred}}
	_, a, err := p.i.store.Redeem(ctx, hash(ch.token), p.i.now(), red)
	switch {
	case errors.Is(err, ErrTaken):
		jsonError(w, http.StatusConflict, "Someone already uses that name. Choose another.")
		return
	case errors.Is(err, ErrNotFound):
		jsonError(w, http.StatusNotFound, inviteExpired)
		return
	case err != nil:
		p.unavailableJSON(w, err)
		return
	}
	p.i.audit(ctx, p.i.Principal(a.ID), "signin.redeemed", "user://"+a.Subject(), api.Values{"kind": string(kind), "method": "passkey"}, false)
	if err := p.startSession(w, r, a); err != nil {
		p.unavailableJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"location": "/done"})
}

// done is where a browser lands after making an account or adding a
// passkey.
func (p *pages) done(w http.ResponseWriter, r *http.Request) {
	a, ok, err := p.session(r)
	if err != nil {
		p.unavailable(w, r, err)
		return
	}
	if !ok {
		p.render(w, r, http.StatusOK, "message", page{Title: "Signed out", Message: "You are not signed in here. Sign in from the app."})
		return
	}
	p.render(w, r, http.StatusOK, "message", page{Title: "Ready", Message: "You're signed in as " + a.Name + ". You can close this page and go back to the app."})
}

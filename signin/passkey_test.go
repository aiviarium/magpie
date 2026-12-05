package signin_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/aiviarium/sparrow/go/client"
	"github.com/descope/virtualwebauthn"

	"github.com/aiviarium/magpie/signin"
)

// authenticator is a person's virtual authenticator with their passkeys.
type authenticator struct {
	rp   virtualwebauthn.RelyingParty
	auth virtualwebauthn.Authenticator
	cred virtualwebauthn.Credential
}

func (e *env) authenticator() *authenticator {
	return &authenticator{rp: virtualwebauthn.RelyingParty{ID: "example.com", Name: "Magpie", Origin: e.base},
		auth: virtualwebauthn.NewAuthenticator(), cred: virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)}
}

var dataCSRF = regexp.MustCompile(`data-csrf="([^"]+)"`)
var dataID = regexp.MustCompile(`data-id="([^"]*)"`)

// call posts JSON as the passkey script does, with the page's CSRF token.
func (b *browser) call(path, page string, body string) (int, string) {
	b.e.t.Helper()
	m := dataCSRF.FindStringSubmatch(page)
	if m == nil {
		b.e.t.Fatalf("no CSRF token on the page: %s", page)
	}
	req, _ := http.NewRequestWithContext(b.e.ctx, "POST", b.url(path), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", m[1])
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	res, out := b.do(req)
	return res.StatusCode, out
}

func location(t *testing.T, code int, body string) string {
	t.Helper()
	var out struct{ Location, Error string }
	_ = json.Unmarshal([]byte(body), &out)
	if code != 200 || out.Location == "" {
		t.Fatalf("passkey: %d %s", code, body)
	}
	return out.Location
}

// openLink opens an invite, reset or credential link and returns its form.
func (b *browser) openLink(link string) (string, string) {
	b.e.t.Helper()
	path, token, _ := strings.Cut(link, "#")
	_, page := b.get(path)
	res, page := b.post("/invite/open", page, url.Values{"token": {token}})
	if res.StatusCode != 200 {
		b.e.t.Fatalf("opening the link: %d %s", res.StatusCode, page)
	}
	return token, page
}

// register makes a passkey with a link and answers the finish's status
// and body.
func (a *authenticator) register(b *browser, link, name string) (int, string) {
	b.e.t.Helper()
	token, page := b.openLink(link)
	in, _ := json.Marshal(map[string]string{"token": token, "name": name})
	code, opts := b.call("/passkey/register/begin", page, string(in))
	if code != 200 {
		return code, opts
	}
	ao, err := virtualwebauthn.ParseAttestationOptions(opts)
	if err != nil {
		b.e.t.Fatal(err)
	}
	resp := virtualwebauthn.CreateAttestationResponse(a.rp, a.auth, a.cred, *ao)
	code, out := b.call("/passkey/register/finish", page, resp)
	if code == 200 {
		a.auth.AddCredential(a.cred)
		a.auth.Options.UserHandle = []byte(ao.UserID)
	}
	return code, out
}

// signIn signs in with the passkey from a sign-in page.
func (a *authenticator) signIn(b *browser, page string) (int, string) {
	b.e.t.Helper()
	id := ""
	if m := dataID.FindStringSubmatch(page); m != nil {
		id = m[1]
	}
	in, _ := json.Marshal(map[string]string{"id": id, "next": map[bool]string{true: "/device"}[id == ""]})
	code, opts := b.call("/passkey/login/begin", page, string(in))
	if code != 200 {
		b.e.t.Fatalf("begin: %d %s", code, opts)
	}
	ao, err := virtualwebauthn.ParseAssertionOptions(opts)
	if err != nil {
		b.e.t.Fatal(err)
	}
	return b.call("/passkey/login/finish", page, virtualwebauthn.CreateAssertionResponse(a.rp, a.auth, a.cred, *ao))
}

// A person makes their account with a passkey, signs in with it through
// the code flow, adds a password with a credential link, and a reset
// replaces both with a new passkey.
func TestPasskeys(t *testing.T) {
	e := newEnv(t)
	in := e.invite(signin.Member)
	key := e.authenticator()
	b := e.browser()
	if code, body := key.register(b, in.Link, "Bo Example"); location(t, code, body) != "/done" {
		t.Fatalf("finish: %s", body)
	}
	if _, body := b.get("/done"); !strings.Contains(body, "signed in as Bo Example") {
		t.Fatalf("done: %s", body)
	}
	creds, err := e.iss.Credentials(e.ctx, in.Account.ID)
	if err != nil || len(creds) != 1 || creds[0].Kind != "passkey" {
		t.Fatalf("credentials: %+v %v", creds, err)
	}
	usedPath, usedToken, _ := strings.Cut(in.Link, "#")
	used := e.browser()
	_, usedPage := used.get(usedPath)
	if res, _ := used.post("/invite/open", usedPage, url.Values{"token": {usedToken}}); res.StatusCode != 404 {
		t.Fatalf("a used invite: %d", res.StatusCode)
	}

	// The code flow, from a browser with no session.
	b2 := e.browser()
	errs := make(chan error, 1)
	c := &client.OIDC{Issuer: e.base, ClientID: signin.ClientID, HTTP: e.http, Out: io.Discard, OpenBrowser: func(u string) error {
		go func() {
			_, page := b2.get(u)
			code, body := key.signIn(b2, page)
			if code != 200 {
				errs <- errors.New("the passkey did not sign in: " + body)
				return
			}
			loc := location(t, code, body)
			if res, body := b2.get(loc); res.StatusCode != 200 || !strings.Contains(body, "Signed in") {
				errs <- errors.New("the sign-in did not reach the client: " + body)
				return
			}
			errs <- nil
		}()
		return nil
	}}
	tok, err := c.AuthCode(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	l, err := e.hubLogin(e.hubAuth(), tok.AccessToken)
	if err != nil || l.Principal != e.iss.Principal(in.Account.ID) {
		t.Fatalf("the hub's login: %+v %v", l, err)
	}

	// Someone else's passkey, unknown here, does not sign in.
	b5 := e.browser()
	_, page := b5.get("/device")
	if code, _ := e.authenticator().signIn(b5, page); code != 401 {
		t.Fatalf("an unknown passkey: %d", code)
	}

	// A credential link adds a password and keeps the passkey.
	link, err := e.iss.CredentialLink(e.ctx, in.Account.ID, e.iss.Principal(in.Account.ID))
	if err != nil || !link.Expires.Equal(e.clock.Now().Add(signin.CredentialLifetime)) {
		t.Fatalf("the link: %+v %v", link, err)
	}
	b3 := e.browser()
	token, form := b3.openLink(link.Link)
	if !strings.Contains(form, "Add a way to sign in") {
		t.Fatalf("the credential page: %s", form)
	}
	if res, body := b3.post("/invite", form, url.Values{"token": {token}, "password": {"bo's new password"}, "password2": {"bo's new password"}}); res.StatusCode != 200 {
		t.Fatalf("adding a password: %d %s", res.StatusCode, body)
	}
	if creds, _ := e.iss.Credentials(e.ctx, in.Account.ID); len(creds) != 2 {
		t.Fatalf("after adding a password: %+v", creds)
	}

	// A reset replaces both with a new passkey; the old one stops working.
	reset, err := e.iss.Reset(e.ctx, in.Account.ID, "local")
	if err != nil {
		t.Fatal(err)
	}
	fresh := e.authenticator()
	if code, body := fresh.register(e.browser(), reset.Link, ""); code != 200 {
		t.Fatalf("the reset: %d %s", code, body)
	}
	if creds, _ := e.iss.Credentials(e.ctx, in.Account.ID); len(creds) != 1 || creds[0].Kind != "passkey" {
		t.Fatalf("after the reset: %+v", creds)
	}
	_, page = b5.get("/device")
	if code, _ := key.signIn(b5, page); code != 401 {
		t.Fatalf("the old passkey after a reset: %d", code)
	}
	b4 := e.browser()
	_, page = b4.get("/device")
	if code, body := fresh.signIn(b4, page); location(t, code, body) != "/device" {
		t.Fatalf("the new passkey goes to %s", body)
	}
}

// Without user verification a passkey does not sign in.
func TestPasskeyNeedsVerification(t *testing.T) {
	e := newEnv(t)
	in := e.invite(signin.Member)
	key := e.authenticator()
	key.auth.Options.UserNotVerified = true
	if code, _ := key.register(e.browser(), in.Link, "Cy Example"); code != 400 {
		t.Fatalf("registering without verification: %d", code)
	}
}

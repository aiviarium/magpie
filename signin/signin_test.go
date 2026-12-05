package signin_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/client"
	"github.com/aiviarium/sparrow/go/names"
	"github.com/aiviarium/sparrow/go/web"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/pg/pgtest"
	pgsignin "github.com/aiviarium/magpie/pg/signin"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/signin"
)

const issuerID = "login.example.test"

// clock is the issuer's clock, which a test moves.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t   *testing.T
	ctx context.Context
	srv *httptest.Server
	// base is the issuer's URL, at a DNS name for passkeys; http
	// dials it at the test server.
	base  string
	http  *http.Client
	iss   *signin.Issuer
	clock *clock
	st    *store.Store
	pool  *pgxpool.Pool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	key, _ := seal.ParseKey(seal.Generate())
	dbURL := pgtest.URL(t)
	st, err := store.Open(ctx, store.Options{URL: dbURL, Key: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	// The issuer has a pool of its own, which a test may close.
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	e := &env{t: t, ctx: ctx, st: st, pool: pool, clock: &clock{t: time.Now()}}
	h := http.NotFoundHandler()
	e.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(e.srv.Close)
	e.base = "https://example.com:" + e.srv.URL[strings.LastIndex(e.srv.URL, ":")+1:]
	tr := e.srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "example.com:") {
			addr = e.srv.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	e.http = &http.Client{Transport: tr}
	e.iss, err = signin.New(ctx, signin.Options{Storage: pgsignin.Storage{Pool: pool}, Key: key, Audit: st.Audit(), Issuer: e.base, IssuerID: issuerID,
		Passwords: true, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, Now: e.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	h = e.iss.Handler()
	return e
}

// browser is a person's browser: cookies, and the issuer's own origin on
// its posts. Each has a client address of its own.
type browser struct {
	e    *env
	c    *http.Client
	addr string
}

var addrs = 0

func (e *env) browser() *browser {
	jar, _ := cookiejar.New(nil)
	c := *e.http
	c.Jar = jar
	addrs++
	return &browser{e: e, c: &c, addr: fmt.Sprintf("10.0.%d.%d", addrs/250, addrs%250+1)}
}

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func (b *browser) do(req *http.Request) (*http.Response, string) {
	b.e.t.Helper()
	req.Header.Set("X-Forwarded-For", b.addr)
	res, err := b.c.Do(req)
	if err != nil {
		b.e.t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, string(body)
}

func (b *browser) get(path string) (*http.Response, string) {
	req, _ := http.NewRequestWithContext(b.e.ctx, "GET", b.url(path), nil)
	return b.do(req)
}

func (b *browser) url(path string) string {
	if strings.HasPrefix(path, "http") {
		return path
	}
	return b.e.base + path
}

// post sends a form with the CSRF token of a page the browser got.
func (b *browser) post(path, page string, form url.Values) (*http.Response, string) {
	b.e.t.Helper()
	if m := csrfField.FindStringSubmatch(page); m != nil && form.Get("csrf") == "" {
		form.Set("csrf", m[1])
	}
	req, _ := http.NewRequestWithContext(b.e.ctx, "POST", b.url(path), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	return b.do(req)
}

// redeem opens an invite link and makes the account.
func (b *browser) redeem(link, name, password string) (*http.Response, string) {
	b.e.t.Helper()
	path, token, _ := strings.Cut(link, "#")
	_, page := b.get(path)
	res, page := b.post("/invite/open", page, url.Values{"token": {token}})
	if res.StatusCode != 200 {
		return res, page
	}
	return b.post("/invite", page, url.Values{"token": {token}, "name": {name}, "password": {password}, "password2": {password}})
}

func (e *env) invite(role signin.Role) signin.Invited {
	e.t.Helper()
	in, err := e.iss.Invite(e.ctx, signin.Invitation{Role: role, Email: "", By: "local"})
	if err != nil {
		e.t.Fatal(err)
	}
	return in
}

// account makes an active account with a password.
func (e *env) account(role signin.Role, name, password string) signin.Account {
	e.t.Helper()
	in := e.invite(role)
	if res, body := e.browser().redeem(in.Link, name, password); res.StatusCode != 200 {
		e.t.Fatalf("redeeming the invite: %d %s", res.StatusCode, body)
	}
	return in.Account
}

func (e *env) oidc(b *browser) (*client.OIDC, chan error) {
	errs := make(chan error, 1)
	return &client.OIDC{Issuer: e.base, ClientID: signin.ClientID, HTTP: e.http, Out: io.Discard,
		OpenBrowser: func(u string) error {
			go func() {
				res, body := b.get(u)
				if res.StatusCode != 200 || !strings.Contains(body, "Signed in") {
					errs <- errors.New("the sign-in did not reach the client: " + body)
					return
				}
				errs <- nil
			}()
			return nil
		}}, errs
}

func (e *env) hubAuth() *web.OIDCAuthenticator {
	e.t.Helper()
	a, err := web.NewOIDCAuthenticator(web.OIDCOptions{Issuer: e.base, ClientID: signin.ClientID, IssuerID: issuerID,
		HTTPClient: e.http, Now: e.clock.Now})
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) hubLogin(a *web.OIDCAuthenticator, token string) (*web.Login, error) {
	r := httptest.NewRequest("GET", "/sparrow/ws", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return a.Authenticate(r)
}

// A person redeems an invite, signs in with code and PKCE through
// Sparrow's client, and the hub's authenticator takes the token as
// user:<account>@<issuer> in the admin and member groups. A refresh
// token used twice revokes its sign-in.
func TestCodeFlowAndRefresh(t *testing.T) {
	e := newEnv(t)
	in := e.invite(signin.Admin)
	b := e.browser()
	if res, body := b.redeem(in.Link, "Ada Example", "correct horse battery"); res.StatusCode != 200 || !strings.Contains(body, "signed in as Ada Example") {
		t.Fatalf("redeeming: %d %s", res.StatusCode, body)
	}

	// The browser has a session from the invite, so it signs in at once.
	c, errs := e.oidc(b)
	tok, err := c.AuthCode(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	hub := e.hubAuth()
	l, err := e.hubLogin(hub, tok.AccessToken)
	if err != nil {
		t.Fatalf("the hub refuses the token: %v", err)
	}
	if l.Principal != e.iss.Principal(in.Account.ID) || l.Principal != names.PersonPrincipal(issuerID, in.Account.Subject()) ||
		!slices.Equal(l.Groups, []string{names.IssuerGroup(issuerID, "admin"), names.IssuerGroup(issuerID, "member")}) {
		t.Fatalf("the hub's login: %+v", l)
	}
	if tok.RefreshToken == "" {
		t.Fatal("no refresh token")
	}

	// The refreshed token is the same sign-in for the hub.
	next, err := c.Refresh(e.ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	l2, err := e.hubLogin(hub, next.AccessToken)
	if err != nil || l2.Principal != l.Principal || l2.Session != l.Session {
		t.Fatalf("the refreshed login: %+v %v (was %+v)", l2, err, l)
	}

	// Using the first refresh token again revokes both.
	var te *client.TokenError
	if _, err := c.Refresh(e.ctx, tok); !errors.As(err, &te) || te.Code != "invalid_grant" {
		t.Fatalf("a reused refresh token: %v", err)
	}
	if _, err := c.Refresh(e.ctx, next); !errors.As(err, &te) {
		t.Fatalf("the replacement still works after a reuse: %v", err)
	}

	// A browser without a session signs in with the password.
	b2 := e.browser()
	done := make(chan struct{})
	c2 := &client.OIDC{Issuer: e.base, ClientID: signin.ClientID, HTTP: e.http, Out: io.Discard, OpenBrowser: func(u string) error {
		go func() {
			defer close(done)
			_, page := b2.get(u)
			id := regexp.MustCompile(`name="id" value="([^"]+)"`).FindStringSubmatch(page)
			if id == nil {
				t.Errorf("no sign-in form: %s", page)
				return
			}
			if res, body := b2.post("/login", page, url.Values{"id": {id[1]}, "login": {"ada example"}, "password": {"correct horse battery"}}); !strings.Contains(body, "Signed in") {
				t.Errorf("signing in: %d %s", res.StatusCode, body)
			}
		}()
		return nil
	}}
	tok2, err := c2.AuthCode(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l, err := e.hubLogin(hub, tok2.AccessToken); err != nil || l.Principal != e.iss.Principal(in.Account.ID) {
		t.Fatalf("after a password sign-in: %+v %v", l, err)
	}
	<-done

	// The audit has the sign-ins, without the name tried.
	page, err := e.st.Audit().List(e.ctx, api.AuditQuery{Actions: []string{"signin.*"}})
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, a := range page.Entries {
		actions = append(actions, a.Action)
	}
	for _, want := range []string{"signin.invite", "signin.redeemed", "signin.succeeded", "signin.refreshReused"} {
		if !slices.Contains(actions, want) {
			t.Errorf("the audit has no %s: %v", want, actions)
		}
	}

	// With the store down, the pages answer 503 and the tokens issued
	// keep working.
	e.pool.Close()
	if res, _ := e.browser().get("/login?id=" + strings.Repeat("ab", 16)); res.StatusCode != 503 {
		t.Fatalf("a page with the store down: %d", res.StatusCode)
	}
	if _, err := e.hubLogin(e.hubAuth(), tok2.AccessToken); err != nil {
		t.Fatalf("a token with the store down: %v", err)
	}
}

func signInPost(b *browser, login, password string) (*http.Response, string) {
	_, page := b.get("/device")
	return b.post("/login", page, url.Values{"next": {"/device"}, "login": {login}, "password": {password}})
}

const wrongAnswer = "The name or password is wrong, or sign-in is paused."

// Five failed passwords pause the account's password sign-in for 15
// minutes, a further failure doubles it, and the answer never says which.
func TestLockout(t *testing.T) {
	e := newEnv(t)
	e.account(signin.Member, "Mo Example", "a long enough secret")
	try := func(pw string) (int, string) {
		res, body := signInPost(e.browser(), "mo example", pw)
		return res.StatusCode, body
	}
	if code, body := try("not the password!"); code != 401 || !strings.Contains(body, wrongAnswer) {
		t.Fatalf("a wrong password: %d %s", code, body)
	}
	if code, body := try("no one at all"); code != 401 || !strings.Contains(body, wrongAnswer) {
		t.Fatal("an unknown name answers differently")
	}
	for range 4 {
		try("still not it!!")
	}
	if code, body := try("a long enough secret"); code != 401 || !strings.Contains(body, wrongAnswer) {
		t.Fatalf("a paused account signed in: %d", code)
	}
	e.clock.Add(15*time.Minute + time.Second)
	if code, body := try("a long enough secret"); code != 200 || !strings.Contains(body, "Sign in a device") {
		t.Fatalf("after the pause: %d %s", code, body)
	}
	// The success cleared the count: five more pause it again, and a
	// sixth after that pause doubles it.
	for range 5 {
		try("wrong again!!!")
	}
	e.clock.Add(15*time.Minute + time.Second)
	try("wrong once more")
	e.clock.Add(15*time.Minute + time.Second)
	if code, _ := try("a long enough secret"); code != 401 {
		t.Fatal("the second pause was not doubled")
	}
	e.clock.Add(15 * time.Minute)
	if code, _ := try("a long enough secret"); code != 200 {
		t.Fatal("the doubled pause did not end")
	}
}

// Ten sign-in attempts a minute per client address; the eleventh answers
// 429 with Retry-After, and another address is not limited.
func TestRateLimit(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	for i := range 10 {
		if res, _ := signInPost(b, "nobody", "whatever it is"); res.StatusCode != 401 {
			t.Fatalf("attempt %d: %d", i+1, res.StatusCode)
		}
	}
	res, _ := signInPost(b, "nobody", "whatever it is")
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" {
		t.Fatalf("the eleventh attempt: %d %q", res.StatusCode, res.Header.Get("Retry-After"))
	}
	if res, _ := signInPost(e.browser(), "nobody", "whatever it is"); res.StatusCode != 401 {
		t.Fatalf("another address: %d", res.StatusCode)
	}
	e.clock.Add(time.Minute)
	if res, _ := signInPost(b, "nobody", "whatever it is"); res.StatusCode != 401 {
		t.Fatalf("a minute later: %d", res.StatusCode)
	}
}

// A post from another site, or without the form's token, is refused.
func TestCSRF(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	_, page := b.get("/device")
	form := func() url.Values { return url.Values{"next": {"/device"}, "login": {"x"}, "password": {"y"}} }
	send := func(f url.Values, hdr map[string]string) int {
		req, _ := http.NewRequestWithContext(e.ctx, "POST", e.base+"/login", strings.NewReader(f.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, _ := b.do(req)
		return res.StatusCode
	}
	token := csrfField.FindStringSubmatch(page)[1]
	withToken := form()
	withToken.Set("csrf", token)
	if c := send(form(), map[string]string{"Sec-Fetch-Site": "same-origin"}); c != 403 {
		t.Errorf("no token: %d", c)
	}
	if c := send(withToken, map[string]string{"Sec-Fetch-Site": "cross-site"}); c != 403 {
		t.Errorf("another site: %d", c)
	}
	if c := send(withToken, map[string]string{"Origin": "https://evil.example.test"}); c != 403 {
		t.Errorf("another origin: %d", c)
	}
	if c := send(withToken, map[string]string{"Origin": e.base}); c != 401 {
		t.Errorf("the issuer's own origin: %d", c)
	}
	other := e.browser()
	req, _ := http.NewRequestWithContext(e.ctx, "POST", e.base+"/login", strings.NewReader(withToken.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if res, _ := other.do(req); res.StatusCode != 403 {
		t.Errorf("another browser's token: %d", res.StatusCode)
	}
}

// The session and CSRF cookies are __Host- cookies, Secure and HttpOnly,
// and every page carries the security headers.
func TestCookiesAndHeaders(t *testing.T) {
	e := newEnv(t)
	e.account(signin.Member, "Cy Example", "another long secret")
	b := e.browser()
	res, page := b.get("/device")
	for k, v := range map[string]string{
		"Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
		"X-Content-Type-Options":  "nosniff", "Referrer-Policy": "no-referrer", "Cache-Control": "no-store",
	} {
		if got := res.Header.Get(k); got != v {
			t.Errorf("%s: %q", k, got)
		}
	}
	if res.Header.Get("Strict-Transport-Security") != "" {
		t.Error("HSTS with a self-signed certificate")
	}
	csrf := cookie(res, "__Host-magpie-csrf")
	if csrf == nil || !csrf.Secure || !csrf.HttpOnly || csrf.Path != "/" || csrf.SameSite != http.SameSiteStrictMode || csrf.Domain != "" {
		t.Errorf("the CSRF cookie: %+v", csrf)
	}
	// The redirect after signing in carries the session cookie.
	b.c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, _ = b.post("/login", page, url.Values{"next": {"/device"}, "login": {"cy example"}, "password": {"another long secret"}})
	s := cookie(res, "__Host-magpie-session")
	if res.StatusCode != 303 || s == nil || !s.Secure || !s.HttpOnly || s.Path != "/" || s.SameSite != http.SameSiteLaxMode || len(s.Value) < 43 {
		t.Fatalf("the session cookie: %d %+v", res.StatusCode, s)
	}
	// Signing in again replaces the session.
	_, page = b.get("/device?user_code=X")
	res, _ = b.post("/login", page, url.Values{"next": {"/device"}, "login": {"cy example"}, "password": {"another long secret"}})
	if s2 := cookie(res, "__Host-magpie-session"); s2 == nil || s2.Value == s.Value {
		t.Fatal("signing in kept the session id")
	}
}

func cookie(res *http.Response, name string) *http.Cookie {
	for _, c := range res.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// An invite works once and expires; a reset replaces the password.
func TestInvites(t *testing.T) {
	e := newEnv(t)
	in := e.invite(signin.Member)
	if in.Account.Active || !strings.HasPrefix(in.Link, e.base+"/invite#") || !in.Expires.Equal(e.clock.Now().Add(signin.InviteLifetime)) {
		t.Fatalf("the invite: %+v", in)
	}
	if res, body := e.browser().redeem(in.Link, "Di Example", "short"); res.StatusCode != 400 || !strings.Contains(body, "at least 12 characters") {
		t.Fatalf("a short password: %d", res.StatusCode)
	}
	if res, _ := e.browser().redeem(in.Link, "Di Example", "di example"+"-ish"); res.StatusCode != 200 {
		t.Fatalf("redeeming: %d", res.StatusCode)
	}
	if res, _ := e.browser().redeem(in.Link, "Di Again", "yet another secret"); res.StatusCode != 404 {
		t.Fatalf("a second use: %d", res.StatusCode)
	}
	if res, body := e.browser().redeem(e.invite(signin.Member).Link, "di example", "a different secret"); res.StatusCode != 400 ||
		!strings.Contains(body, "already uses that name") {
		t.Fatalf("a taken name: %d", res.StatusCode)
	}
	late := e.invite(signin.Member)
	e.clock.Add(signin.InviteLifetime + time.Second)
	if res, _ := e.browser().redeem(late.Link, "Ed Example", "too late for this"); res.StatusCode != 404 {
		t.Fatalf("an expired invite: %d", res.StatusCode)
	}

	reset, err := e.iss.Reset(e.ctx, in.Account.ID, "local")
	if err != nil {
		t.Fatal(err)
	}
	if !reset.Expires.Equal(e.clock.Now().Add(signin.ResetLifetime)) {
		t.Fatalf("the reset lasts until %v", reset.Expires)
	}
	if res, _ := e.browser().redeem(reset.Link, "", "the new password"); res.StatusCode != 200 {
		t.Fatalf("redeeming the reset: %d", res.StatusCode)
	}
	if res, _ := signInPost(e.browser(), "di example", "di example-ish"); res.StatusCode != 401 {
		t.Fatal("the old password still works")
	}
	if res, _ := signInPost(e.browser(), "di example", "the new password"); res.StatusCode != 200 {
		t.Fatal("the new password does not")
	}
}

// A device signs in with a code a signed-in person confirms; polling
// faster than the interval answers slow_down.
func TestDeviceFlow(t *testing.T) {
	e := newEnv(t)
	e.account(signin.Member, "Flo Example", "the device secret")
	post := func(path string, f url.Values) map[string]any {
		res, err := e.http.PostForm(e.base+path, f)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(res.Body).Decode(&m)
		return m
	}
	d := post("/device_authorization", url.Values{"client_id": {signin.ClientID}, "scope": {"openid offline_access"}})
	code, _ := d["user_code"].(string)
	dc, _ := d["device_code"].(string)
	if code == "" || dc == "" {
		t.Fatalf("the device authorization: %v", d)
	}
	poll := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {dc}, "client_id": {signin.ClientID}}
	if m := post("/oauth/token", poll); m["error"] != "authorization_pending" {
		t.Fatalf("the first poll: %v", m)
	}
	if m := post("/oauth/token", poll); m["error"] != "slow_down" {
		t.Fatalf("polling at once: %v", m)
	}
	b := e.browser()
	res, page := signInPost(b, "flo example", "the device secret")
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	if res, body := b.post("/device", page, url.Values{"user_code": {code}, "action": {"approve"}}); res.StatusCode != 200 ||
		!strings.Contains(body, "Your device is signed in") {
		t.Fatalf("approving: %d %s", res.StatusCode, body)
	}
	e.clock.Add(6 * time.Second)
	m := post("/oauth/token", poll)
	tok, _ := m["access_token"].(string)
	if tok == "" {
		t.Fatalf("the token: %v", m)
	}
	if l, err := e.hubLogin(e.hubAuth(), tok); err != nil || !slices.Contains(l.Groups, names.IssuerGroup(issuerID, "member")) {
		t.Fatalf("the device's login: %+v %v", l, err)
	}
}

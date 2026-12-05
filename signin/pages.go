package signin

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"html/template"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zitadel/oidc/v3/pkg/op"
)

//go:embed web
var webFiles embed.FS

// The issuer's cookies. The session's is Lax, because a client's redirect
// to authorize is a cross-site navigation; the CSRF one is Strict.
const (
	sessionCookie = "__Host-magpie-session"
	csrfCookie    = "__Host-magpie-csrf"
)

const csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; " +
	"form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

type pages struct {
	i    *Issuer
	tmpl *template.Template
}

func newPages(i *Issuer) (*pages, error) {
	t, err := template.ParseFS(webFiles, "web/*.html")
	if err != nil {
		return nil, err
	}
	return &pages{i: i, tmpl: t}, nil
}

// page is what a page template is given.
type page struct {
	Title   string
	CSRF    string
	Error   string
	Message string
	// The sign-in form.
	RequestID, Next, Login string
	Passwords              bool
	// The invite form.
	Token, Kind, Name string
	// The device form.
	UserCode, Who string
}

// Handler serves the issuer: op's endpoints and Magpie's pages, behind
// the headers, the rate limits and, for pages, the CSRF check.
func (i *Issuer) Handler() http.Handler {
	p := i.pages
	signIn := newLimiter(10, i.now).wrap(i.addr, http.HandlerFunc(p.signIn))
	redeem := newLimiter(10, i.now)
	token := newLimiter(60, i.now)
	static, _ := fs.Sub(webFiles, "web/static")
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /login", p.signInForm)
	mux.Handle("POST /login", p.post(signIn))
	mux.HandleFunc("GET /invite", p.inviteOpening)
	mux.Handle("POST /invite/open", p.post(redeem.wrap(i.addr, http.HandlerFunc(p.inviteForm))))
	mux.Handle("POST /invite", p.post(redeem.wrap(i.addr, http.HandlerFunc(p.redeem))))
	mux.HandleFunc("GET /device", p.deviceForm)
	mux.Handle("POST /device", p.post(http.HandlerFunc(p.device)))
	mux.HandleFunc("GET /signed-out", func(w http.ResponseWriter, r *http.Request) {
		p.render(w, r, http.StatusOK, "message", page{Title: "Signed out", Message: "You are signed out. You can close this page."})
	})
	mux.Handle("/end_session", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.endSession(w, r)
		i.provider.ServeHTTP(w, r)
	}))
	mux.Handle("/oauth/token", token.wrap(i.addr, i.provider))
	mux.Handle("/", i.provider)
	return headers(i.o.HSTS, mux)
}

func headers(hsts bool, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", csp)
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Cache-Control", "no-store")
		if hsts {
			hd.Set("Strict-Transport-Security", "max-age=31536000")
		}
		h.ServeHTTP(w, r)
	})
}

// csrf returns the form token of the request's pre-session, setting its
// cookie when there is none.
func (p *pages) csrf(w http.ResponseWriter, r *http.Request) string {
	pre := ""
	if c, err := r.Cookie(csrfCookie); err == nil && c.Value != "" {
		pre = c.Value
	} else {
		pre = randomToken()
		http.SetCookie(w, &http.Cookie{Name: csrfCookie, Value: pre, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	}
	return p.formToken(pre)
}

func (p *pages) formToken(pre string) string {
	m := hmac.New(sha256.New, p.i.csrfKey)
	m.Write([]byte(pre))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// post accepts a change only from the issuer's own origin, with a form
// token that matches its pre-session cookie.
func (p *pages) post(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		site := r.Header.Get("Sec-Fetch-Site")
		sameOrigin := site == "same-origin" || site == "none" || site == "" && r.Header.Get("Origin") == p.i.o.Issuer
		c, err := r.Cookie(csrfCookie)
		if !sameOrigin || err != nil || r.ParseForm() != nil ||
			!hmac.Equal([]byte(r.PostForm.Get("csrf")), []byte(p.formToken(c.Value))) {
			p.render(w, r, http.StatusForbidden, "message", page{Title: "Refused",
				Error: "This form came from somewhere else or has expired. Go back, reload the page and try again."})
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (p *pages) render(w http.ResponseWriter, r *http.Request, code int, name string, pg page) {
	if pg.CSRF == "" {
		pg.CSRF = p.csrf(w, r)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	if err := p.tmpl.ExecuteTemplate(w, name+".html", pg); err != nil {
		p.i.log.Warn("rendering a sign-in page failed", "page", name, "err", err)
	}
}

// unavailable answers a store failure: 503, while tokens already issued
// keep working.
func (p *pages) unavailable(w http.ResponseWriter, r *http.Request, err error) {
	p.i.log.Error("the sign-in pages cannot reach the store", "err", err)
	p.render(w, r, http.StatusServiceUnavailable, "message", page{Title: "Unavailable",
		Error: "Sign-in is unavailable right now. Try again in a few minutes."})
}

func (p *pages) expired(w http.ResponseWriter, r *http.Request, what string) {
	p.render(w, r, http.StatusNotFound, "message", page{Title: "Expired", Error: what})
}

// session is the account of the request's browser session, if any.
func (p *pages) session(r *http.Request) (Account, bool, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return Account{}, false, nil
	}
	a, err := p.i.store.Session(r.Context(), hash(c.Value), p.i.now(), SessionIdle)
	if errors.Is(err, errNotFound) {
		return Account{}, false, nil
	}
	return a, err == nil, err
}

// startSession replaces the request's browser session with a new one.
func (p *pages) startSession(w http.ResponseWriter, r *http.Request, a Account) error {
	ctx := r.Context()
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := p.i.store.DeleteSession(ctx, hash(c.Value)); err != nil {
			return err
		}
	}
	id, now := randomToken(), p.i.now()
	if err := p.i.store.CreateSession(ctx, hash(id), a.ID, now, now.Add(SessionMax)); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: id, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: int(SessionMax / time.Second)})
	return nil
}

func (p *pages) endSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := p.i.store.DeleteSession(r.Context(), hash(c.Value)); err != nil {
			p.i.log.Warn("ending a browser session failed", "err", err)
		}
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

// finish completes an authorization request for an account and sends the
// browser to op's callback, which redirects to the client.
func (p *pages) finish(w http.ResponseWriter, r *http.Request, req *authRequest, a Account, amr []string) {
	if err := p.i.store.CompleteAuthRequest(r.Context(), req.ID, a.ID, p.i.now(), amr); err != nil {
		p.unavailable(w, r, err)
		return
	}
	ctx := op.ContextWithIssuer(r.Context(), p.i.o.Issuer)
	http.Redirect(w, r, op.AuthCallbackURL(p.i.provider)(ctx, req.GetID()), http.StatusSeeOther)
}

func (p *pages) request(ctx context.Context, id string) (*authRequest, error) {
	rid, err := parseID(id)
	if err != nil {
		return nil, err
	}
	return p.i.store.AuthRequest(ctx, rid, p.i.now())
}

const requestExpired = "This sign-in has expired. Start again from the app."

// signInForm is where op sends a browser to sign in. A browser session
// signs in at once, unless the client asked for prompt=login.
func (p *pages) signInForm(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	req, err := p.request(r.Context(), id)
	if errors.Is(err, errNotFound) {
		p.expired(w, r, requestExpired)
		return
	}
	if err != nil {
		p.unavailable(w, r, err)
		return
	}
	if !slices.Contains(req.Request.Prompt, "login") {
		a, ok, err := p.session(r)
		if err != nil {
			p.unavailable(w, r, err)
			return
		}
		if ok {
			p.finish(w, r, req, a, []string{"pwd"})
			return
		}
	}
	p.render(w, r, http.StatusOK, "signin", page{Title: "Sign in", RequestID: id, Passwords: p.i.o.Passwords})
}

// signIn checks a password, starts a browser session, and goes on to the
// authorization request or the device page.
func (p *pages) signIn(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	pg := page{Title: "Sign in", RequestID: f.Get("id"), Next: f.Get("next"), Login: f.Get("login"), Passwords: p.i.o.Passwords}
	if pg.Next != "" && !strings.HasPrefix(pg.Next, "/device") {
		pg.Next = ""
	}
	var req *authRequest
	if pg.Next == "" {
		var err error
		if req, err = p.request(r.Context(), pg.RequestID); errors.Is(err, errNotFound) {
			p.expired(w, r, requestExpired)
			return
		} else if err != nil {
			p.unavailable(w, r, err)
			return
		}
	}
	if !p.i.o.Passwords {
		pg.Error = "This server signs in with passkeys only."
		p.render(w, r, http.StatusBadRequest, "signin", pg)
		return
	}
	a, err := p.i.checkPassword(r.Context(), f.Get("login"), f.Get("password"))
	if errors.Is(err, errSignIn) {
		pg.Error = "The name or password is wrong, or sign-in is paused. Try again later."
		p.render(w, r, http.StatusUnauthorized, "signin", pg)
		return
	}
	if err == nil {
		err = p.startSession(w, r, a)
	}
	if err != nil {
		p.unavailable(w, r, err)
		return
	}
	if req == nil {
		http.Redirect(w, r, pg.Next, http.StatusSeeOther)
		return
	}
	p.finish(w, r, req, a, []string{"pwd"})
}

// inviteOpening is the page an invite link opens. The token is in the
// fragment, which never reaches a server or its logs; the page's script
// posts it.
func (p *pages) inviteOpening(w http.ResponseWriter, r *http.Request) {
	p.render(w, r, http.StatusOK, "opening", page{Title: "Your invite"})
}

const inviteExpired = "This link has been used or has expired. Ask your administrator for a new one."

func (p *pages) inviteForm(w http.ResponseWriter, r *http.Request) {
	token := r.PostForm.Get("token")
	kind, a, err := p.i.store.Invite(r.Context(), hash(token), p.i.now())
	if errors.Is(err, errNotFound) {
		p.expired(w, r, inviteExpired)
		return
	}
	if err != nil {
		p.unavailable(w, r, err)
		return
	}
	name := a.Name
	if a.Login == "" && name == "Invited person" {
		name = ""
	}
	p.render(w, r, http.StatusOK, "invite", page{Title: inviteTitle(kind), Token: token, Kind: string(kind), Name: name, Passwords: p.i.o.Passwords})
}

func inviteTitle(k InviteKind) string {
	if k == KindReset {
		return "Set a new password"
	}
	return "Make your account"
}

// redeem uses an invite: it names and activates the account, or replaces
// its credentials, and signs the browser in.
func (p *pages) redeem(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	token := f.Get("token")
	ctx := r.Context()
	kind, a, err := p.i.store.Invite(ctx, hash(token), p.i.now())
	if errors.Is(err, errNotFound) {
		p.expired(w, r, inviteExpired)
		return
	}
	if err != nil {
		p.unavailable(w, r, err)
		return
	}
	pg := page{Title: inviteTitle(kind), Token: token, Kind: string(kind), Name: strings.TrimSpace(f.Get("name")), Passwords: p.i.o.Passwords}
	again := func(msg string) {
		pg.Error = msg
		p.render(w, r, http.StatusBadRequest, "invite", pg)
	}
	red := Redemption{Name: pg.Name, Login: strings.ToLower(pg.Name)}
	if kind == KindReset {
		red.Name, red.Login = a.Name, a.Login
	} else if n := utf8.RuneCountInString(pg.Name); n == 0 || n > 100 {
		again("Give a name of up to 100 characters.")
		return
	}
	if !p.i.o.Passwords {
		again("This server signs in with passkeys only.")
		return
	}
	pw := f.Get("password")
	if err := CheckNewPassword(pw, red.Name, a.Email); err != nil {
		again(sentence(err.Error()))
		return
	}
	if pw != f.Get("password2") {
		again("The two passwords differ.")
		return
	}
	red.PasswordHash = HashPassword(pw)
	_, a, err = p.i.store.Redeem(ctx, hash(token), p.i.now(), red)
	switch {
	case errors.Is(err, errTaken):
		again("Someone already uses that name. Choose another.")
		return
	case errors.Is(err, errNotFound):
		p.expired(w, r, inviteExpired)
		return
	case err != nil:
		p.unavailable(w, r, err)
		return
	}
	p.i.audit(ctx, p.i.Principal(a.ID), "signin.redeemed", "user://"+a.Subject(), map[string]any{"kind": string(kind)}, false)
	if err := p.startSession(w, r, a); err != nil {
		p.unavailable(w, r, err)
		return
	}
	p.render(w, r, http.StatusOK, "message", page{Title: "Ready", Message: "You're signed in as " + a.Name + ". You can close this page and sign in from the app."})
}

func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

// deviceForm asks a signed-in person to confirm a device's code; without
// a session it signs them in first.
func (p *pages) deviceForm(w http.ResponseWriter, r *http.Request) {
	code := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("user_code")))
	a, ok, err := p.session(r)
	if err != nil {
		p.unavailable(w, r, err)
		return
	}
	if !ok {
		next := "/device"
		if code != "" {
			next += "?user_code=" + code
		}
		p.render(w, r, http.StatusOK, "signin", page{Title: "Sign in", Next: next, Passwords: p.i.o.Passwords})
		return
	}
	p.render(w, r, http.StatusOK, "device", page{Title: "Sign in a device", UserCode: code, Who: a.Name})
}

func (p *pages) device(w http.ResponseWriter, r *http.Request) {
	a, ok, err := p.session(r)
	if err != nil {
		p.unavailable(w, r, err)
		return
	}
	if !ok {
		p.deviceForm(w, r)
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.PostForm.Get("user_code")))
	deny := r.PostForm.Get("action") == "deny"
	err = p.i.store.CompleteDevice(r.Context(), code, a.ID, p.i.now(), deny)
	if errors.Is(err, errNotFound) {
		p.render(w, r, http.StatusNotFound, "device", page{Title: "Sign in a device", UserCode: code, Who: a.Name,
			Error: "That code is wrong or has expired. Check it on your device."})
		return
	}
	if err != nil {
		p.unavailable(w, r, err)
		return
	}
	if deny {
		p.render(w, r, http.StatusOK, "message", page{Title: "Refused", Message: "The device was not signed in. You can close this page."})
		return
	}
	p.i.audit(r.Context(), p.i.Principal(a.ID), "signin.succeeded", "user://"+a.Subject(), map[string]any{"method": "device"}, false)
	p.render(w, r, http.StatusOK, "message", page{Title: "Device signed in", Message: "Your device is signed in. You can close this page."})
}

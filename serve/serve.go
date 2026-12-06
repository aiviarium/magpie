// Package serve is `magpie serve`: node magpie of its hub. It opens the
// store and the parts, builds the facets, controls its slice of the hub's
// document and dials in as node magpie (slicectl), and serves the local
// socket to root and the magpie account, whether or not the hub link is
// up. One magpie serve runs per database: it does the parts' background
// work itself.
package serve

import (
	"github.com/aiviarium/magpie/pg"

	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/client"
	"github.com/aiviarium/sparrow/go/keyauth"
	"github.com/aiviarium/sparrow/go/names"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/pipe"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/facets"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/parts"
	pgsignin "github.com/aiviarium/magpie/pg/signin"
	"github.com/aiviarium/magpie/pg/store"
	"github.com/aiviarium/magpie/release"
	"github.com/aiviarium/magpie/replica"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/signin"
	"github.com/aiviarium/magpie/slicectl"
	"github.com/aiviarium/magpie/upgrade"
)

// Options configure Run.
type Options struct {
	Config *config.Server
	// Version is the program's, which the local status reports.
	Version string
	// SocketPath is the local socket; "" serves none.
	SocketPath string
	// LocalUIDs may use the local socket besides root.
	LocalUIDs []uint32
	// Connect connects a node to the hub; nil dials hub.link.
	Connect slicectl.Connect
	// Hub tunes the slice controller: its intervals and Session. Its
	// other fields are filled in.
	Hub slicectl.Options
	// Upgrade is the upgrade unit's channel; nil for a server that cannot
	// upgrade itself, such as in tests.
	Upgrade *upgrade.Channel
	// ReplicaEnv is added to the live documents' replica's environment,
	// such as its tuning in tests.
	ReplicaEnv []string
	// Ready, if set, is called once node magpie has dialed in.
	Ready func(*Server)
	Log   *slog.Logger
}

// Server is a running magpie serve.
type Server struct {
	o      Options
	log    *slog.Logger
	store  *store.Store
	parts  *parts.Parts
	ctl    *slicectl.Controller
	issuer *signin.Issuer
	// signInAddr is the sign-in listener's address.
	signInAddr net.Addr
	// documents says why live documents are off, when they are.
	documents string
}

// Run serves until ctx ends.
func Run(ctx context.Context, o Options) error {
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := o.Config
	key, err := seal.LoadKey(c.SecretKeyFile)
	if err != nil {
		return fmt.Errorf("the sealing key: %w", err)
	}
	url, err := config.ReadSecret(c.Database.URLFile)
	if err != nil {
		return fmt.Errorf("the database URL: %w", err)
	}
	link, err := client.ParseNodeLink(c.Hub.Link)
	if err != nil {
		return fmt.Errorf("hub.link: %w", err)
	}
	ctlKey, err := keyauth.LoadOrCreate(c.Hub.KeyFile)
	if err != nil {
		return fmt.Errorf("the controller key: %w", err)
	}
	cred, err := LinkCredential(c.Hub.LinkCredentialFile)
	if err != nil {
		return fmt.Errorf("node %s's link credential: %w", link.ID, err)
	}
	st, err := store.Open(ctx, store.Options{URL: url, Key: key, Logger: log.With("part", "store")})
	if err != nil {
		return err
	}
	defer st.Close()
	storages, err := pg.Storages(st.Pool(), st, st, log.With("part", "data"))
	if err != nil {
		return err
	}
	p, err := parts.Open(ctx, parts.Options{Storages: storages, Platform: st, Key: key, Signals: st, DataDir: c.DataDir,
		SettingsDefaults: c.Settings.Defaults, SettingsFixed: c.Settings.Fixed, Log: log})
	if err != nil {
		return err
	}
	s := &Server{o: o, log: log, store: st, parts: p}
	var signInWork map[string]func(context.Context) error
	if c.SignIn.Enabled {
		if signInWork, err = s.startSignIn(ctx, key); err != nil {
			return err
		}
	}
	server := &facets.Server{Version: strings.TrimPrefix(o.Version, "v"), Source: release.Source{Repo: c.Release.Repo, URL: c.Release.URL},
		Upgrade: o.Upgrade, BackupsDir: filepath.Join(c.DataDir, "backups")}
	hubDeps := p.Deps(facets.Deps{Platform: st, Caller: HubCaller, AdminGroups: c.Access.Admins, Accounts: s.issuer, Server: server, Log: log})
	hubFacets, err := facets.Build(hubDeps)
	if err != nil {
		return err
	}
	ho := o.Hub
	ho.Connect = o.Connect
	if ho.Connect == nil {
		ho.Connect = func(ctx context.Context, n *node.Node, _ bool) error {
			return n.Dial(ctx, link.URL, c.Hub.DialOptions(link))
		}
	}
	ho.Key, ho.Audience = ctlKey, keyauth.Audience(link.URL)
	ho.Slice, ho.Node = c.Hub.Slice, link.ID
	ho.LinkSecret, ho.LinkCredential = config.LinkSecret, cred
	ho.Admins, ho.Members = c.Access.Admins, c.Access.Members
	ho.Facets, ho.Interfaces = hubFacets, interfaces.Docs(interfaces.All()...)
	ho.Log = log.With("part", "hub")
	if o.Ready != nil {
		onChange := ho.OnChange
		ready := false
		ho.OnChange = func(st slicectl.Status) {
			if onChange != nil {
				onChange(st)
			}
			if st.Linked && !ready {
				ready = true
				o.Ready(s)
			}
		}
	}
	s.ctl = slicectl.New(ho)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	n := 0
	start := func(name string, f func(context.Context) error) {
		n++
		go func() {
			defer func() { done <- struct{}{} }()
			if err := f(ctx); err != nil && ctx.Err() == nil {
				log.Error("background work stopped", "part", name, "err", err)
			}
		}()
	}
	for _, f := range p.Background() {
		start("parts", f)
	}
	for name, f := range signInWork {
		start(name, f)
	}
	start("jobs", st.Jobs().Work)
	if o.Upgrade != nil {
		// Only a server that can upgrade reads the release source on a
		// schedule; tests and the dev host do not.
		start("releases", func(ctx context.Context) error { facets.WatchReleases(ctx, hubDeps); return nil })
	}
	if err := replica.CheckBun(c.Documents.Bun); err != nil {
		s.documents = err.Error()
		log.Warn("live documents are off: the live methods of magpie.documents answer unavailable", "why", err)
	} else {
		r := replica.New(replica.Options{Bun: c.Documents.Bun, Dir: filepath.Join(c.DataDir, "replica"), Table: p.Documents.TableFacet,
			Env: o.ReplicaEnv, Log: log.With("part", "replica")})
		p.Documents.SetLink(r)
		start("replica", r.Run)
	}
	if o.SocketPath != "" {
		local, err := facets.Build(p.Deps(facets.Deps{Platform: st, Caller: LocalCaller, Server: server, Log: log}))
		if err != nil {
			return err
		}
		lf, err := s.localFacet()
		if err != nil {
			return err
		}
		ln, err := listenLocal(o.SocketPath)
		if err != nil {
			return err
		}
		go func() {
			<-ctx.Done()
			_ = ln.Close()
		}()
		start("local", func(ctx context.Context) error { return s.serveLocal(ctx, ln, append(local, lf)) })
	}
	start("hub", s.ctl.Run)
	<-ctx.Done()
	for range n {
		<-done
	}
	return nil
}

// startSignIn makes Magpie's own issuer and listens for it; the work it
// returns serves the listener, rotates keys and renews the certificate.
func (s *Server) startSignIn(ctx context.Context, key *seal.Key) (map[string]func(context.Context) error, error) {
	c := s.o.Config
	si := c.SignIn
	var proxies []netip.Prefix
	for _, p := range si.TrustedProxies {
		pr, _ := config.ParsePrefix(p) // checked by config
		proxies = append(proxies, pr)
	}
	iss, err := signin.New(ctx, signin.Options{Storage: pgsignin.Storage{Pool: s.store.Pool()}, Key: key, Audit: s.store.Audit(), Issuer: si.Issuer, IssuerID: si.IssuerID,
		Passwords: *si.Passwords, Redirects: si.Redirects, TrustedProxies: proxies, HSTS: si.TLSCert != "", Log: s.log.With("part", "signin")})
	if err != nil {
		return nil, err
	}
	var certs *signin.Certs
	if si.TLSCert != "" {
		certs, err = signin.OperatorCerts(si.TLSCert, si.TLSKey)
	} else {
		u, _ := url.Parse(si.Issuer)
		certs, err = signin.OwnCerts(c.CAFile(), c.CAKeyFile(), []string{u.Hostname()}, nil)
	}
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", si.Listen)
	if err != nil {
		return nil, fmt.Errorf("the sign-in cannot listen on signIn.listen %s: %w", si.Listen, err)
	}
	s.issuer, s.signInAddr = iss, ln.Addr()
	srv := &http.Server{Handler: iss.Handler(), ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{GetCertificate: certs.GetCertificate, MinVersion: tls.VersionTLS12},
		ErrorLog:  slog.NewLogLogger(s.log.Handler(), slog.LevelDebug)}
	return map[string]func(context.Context) error{
		"signin": iss.Run,
		"signin-listener": func(ctx context.Context) error {
			go func() {
				<-ctx.Done()
				_ = srv.Close()
			}()
			if err := srv.ServeTLS(ln, "", ""); !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
		"signin-certificate": func(ctx context.Context) error {
			t := time.NewTicker(24 * time.Hour)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-t.C:
					if err := certs.Renew(); err != nil {
						s.log.Warn("renewing the sign-in's certificate failed", "err", err)
					}
				}
			}
		},
	}, nil
}

// SignInAddr is the sign-in listener's address; nil while sign-in is off.
func (s *Server) SignInAddr() net.Addr { return s.signInAddr }

// HubCaller is who a call over the hub acts for: the principal and groups
// the hub forwards on node magpie's trusted link.
func HubCaller(_ context.Context, call *session.ServerCall) api.Actor {
	p, ok := call.Principal()
	if !ok || !names.IsPrincipal(p) {
		return api.Actor{}
	}
	a := api.Actor{Principal: p}
	if gs, ok := call.Groups(); ok {
		for _, g := range gs {
			if strings.HasPrefix(g, "group:") && names.IsPrincipal(g) {
				a.Groups = append(a.Groups, g)
			}
		}
	}
	return a
}

// LocalCaller is the actor of the local socket, which holds every level.
func LocalCaller(context.Context, *session.ServerCall) api.Actor {
	return api.Actor{Principal: "local", Local: true}
}

// LinkCredential reads node magpie's link credential, making it on first
// start, so a restart dials in with the same one.
func LinkCredential(path string) (string, error) {
	if v, err := config.ReadSecret(path); err == nil {
		return v, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	v := base64.RawURLEncoding.EncodeToString(b)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(v + "\n"); err != nil {
		_ = f.Close()
		return "", err
	}
	return v, f.Close()
}

// LocalFacet is the facet only the local socket publishes.
const LocalFacet = "magpie.local"

func (s *Server) localFacet() (*node.Facet, error) {
	t := sval.New(conform.Facet(interfaces.Local, LocalFacet))
	return conform.Bind(interfaces.Local, LocalFacet, map[string]session.Handler{
		"Local.status": session.HandlerFunc(func(ctx context.Context, _ *session.ServerCall) (any, error) {
			v := s.ctl.Status()
			mig, err := s.store.Migration(ctx)
			if err != nil {
				return nil, err
			}
			out := map[string]any{"version": s.o.Version, "migration": uint64(mig), "linked": v.Linked, "slice": s.o.Config.Hub.Slice,
				"controller": s.ctl.Principal(), "revision": v.Revision}
			if !v.Since.IsZero() {
				out["since"] = v.Since
			}
			if v.Problem != "" {
				out["problem"] = v.Problem
			}
			if s.documents != "" {
				out["documents"] = s.documents
			}
			return t.Struct("LocalStatus", out)
		}),
		"Local.invite": session.HandlerFunc(s.localInvite(t)),
	})
}

// Parts are the parts the server runs on.
func (s *Server) Parts() *parts.Parts { return s.parts }

// localInvite makes an invite to Magpie's own sign-in, for `magpie
// account invite --local`.
func (s *Server) localInvite(t *sval.Types) func(context.Context, *session.ServerCall) (any, error) {
	return func(ctx context.Context, call *session.ServerCall) (any, error) {
		if s.issuer == nil {
			return nil, &session.Error{Code: status.FailedPrecondition, Message: "Magpie's own sign-in is off (signIn.enabled in server.json)"}
		}
		in, err := call.Input()
		if err != nil {
			return nil, err
		}
		m, err := t.Fields("LocalInvite", in)
		if err != nil {
			return nil, err
		}
		role := signin.Member
		if m["admin"] == true {
			role = signin.Admin
		}
		inv, err := s.issuer.Invite(ctx, signin.Invitation{Role: role, Name: sval.String(m, "name"), Email: sval.String(m, "email"),
			Lifetime: time.Duration(sval.Uint(m, "hours")) * time.Hour, By: "local"})
		if err != nil {
			return nil, err
		}
		return t.Struct("LocalInvited", map[string]any{"link": inv.Link, "expiresAt": inv.Expires})
	}
}

// Status is the hub link's status.
func (s *Server) Status() slicectl.Status { return s.ctl.Status() }

func listenLocal(path string) (*pipe.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(path)
	return pipe.Listen(path, &pipe.ListenOptions{Mode: 0o660})
}

func (s *Server) allowed(uid uint32) bool {
	if uid == 0 || uid == uint32(os.Getuid()) {
		return true
	}
	for _, u := range s.o.LocalUIDs {
		if u == uid {
			return true
		}
	}
	return false
}

func (s *Server) serveLocal(ctx context.Context, ln *pipe.Listener, fs []*node.Facet) error {
	n := node.New(node.Options{ID: "magpie", SchemaName: "magpie-local", Logger: s.log})
	for _, f := range fs {
		if _, err := n.Add(ctx, f); err != nil {
			return fmt.Errorf("the local socket cannot publish %s: %w", f.Def.Name, err)
		}
	}
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		cred, ok := conn.Peer()
		if !ok || !s.allowed(cred.UID) {
			s.log.Warn("refused a local connection", "uid", cred.UID)
			go func() {
				_ = conn.Close(status.PermissionDenied, "only root and the magpie account may use this socket")
			}()
			continue
		}
		go func() {
			hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := n.Serve(hctx, conn, nil); err != nil {
				s.log.Debug("a local handshake failed", "err", err)
			}
		}()
	}
}

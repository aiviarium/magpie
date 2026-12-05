// Command devhub runs a Magpie to develop and test clients against, in one
// process on loopback: a hub with the Web Profile and `magpie serve` as
// node magpie on a fresh database of the Postgres server given with
// -postgres (or MAGPIE_TEST_POSTGRES), which is dropped on exit. It seeds
// the project Launch Pad (LP) with issues to try, runs a demo plugin whose
// action on change requests answers its runs, and declares the app demo
// (one collection and one setting) through magpie.apps.
//
// Tokens are made at start and printed, with the hub's address and the
// configuration a desktop page would get, as one line of JSON on stdout.
// Nothing is kept: the state is a temporary directory, removed on exit.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/sparrow/go/admin"
	"github.com/aiviarium/sparrow/go/adminiface"
	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/hub"
	"github.com/aiviarium/sparrow/go/keyauth"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/web"
	"github.com/aiviarium/sparrow/go/wire"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/pg/pgtest"
	"github.com/aiviarium/magpie/seal"
	"github.com/aiviarium/magpie/serve"
	"github.com/aiviarium/magpie/slicectl"
)

// Info is the line devhub prints when it is ready.
type Info struct {
	URL    string `json:"url"`    // the hub, which serves -frontend at /
	Owner  string `json:"owner"`  // the owner's bearer token: user:ada in group:admin
	Member string `json:"member"` // a member's: user:mo in group:member
	// Config is what a desktop app's Go side would give its page
	// (window.sparrowHost.HubConfig): this hub, signed in as the owner.
	Config map[string]any `json:"config"`
}

func main() {
	listen := flag.String("listen", "127.0.0.1:0", "address of the page and the hub (loopback only)")
	frontend := flag.String("frontend", "", "a directory to serve at the hub's root, such as a client's web build; none by default")
	verbose := flag.Bool("v", false, "log to stderr")
	bun := flag.String("bun", lookBun(), "the Bun that runs the live documents' replica; without one the live methods answer unavailable")
	pg := flag.String("postgres", os.Getenv(pgtest.Env), "a Postgres server, such as the one make pg-up prints: Magpie runs on a fresh database there, removed on exit")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, options{listen: *listen, frontend: *frontend, postgres: *pg, bun: *bun, verbose: *verbose, ready: func(info Info) {
		line, _ := json.Marshal(info)
		fmt.Println(string(line))
	}})
	if err != nil {
		fmt.Fprintln(os.Stderr, "devhub:", err)
		os.Exit(1)
	}
}

type options struct {
	listen, frontend, postgres, bun string
	verbose                         bool
	ready                           func(Info)
}

// lookBun is the default Bun: $MAGPIE_BUN, else bun on $PATH.
func lookBun() string {
	if b := os.Getenv("MAGPIE_BUN"); b != "" {
		return b
	}
	b, _ := exec.LookPath("bun")
	return b
}

func token() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func run(ctx context.Context, opts options) error {
	if opts.postgres == "" {
		return fmt.Errorf("the dev host needs Postgres: give -postgres URL or set %s (make pg-up prints one)", pgtest.Env)
	}
	var dist fs.FS
	if opts.frontend != "" {
		if _, err := os.Stat(filepath.Join(opts.frontend, "index.html")); err != nil {
			return fmt.Errorf("no index.html in %s: %w", opts.frontend, err)
		}
		dist = os.DirFS(opts.frontend)
	}
	log := slog.New(slog.DiscardHandler)
	if opts.verbose {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	host, _, err := net.SplitHostPort(opts.listen)
	if err != nil {
		return err
	}
	if ip, err := netip.ParseAddr(host); err != nil || !ip.IsLoopback() {
		return errors.New("devhub listens on loopback only: it prints its tokens")
	}
	dir, err := os.MkdirTemp("", "magpie-devhub-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	dbURL, drop, err := freshDatabase(ctx, opts.postgres)
	if err != nil {
		return err
	}
	defer drop()

	ln, err := net.Listen("tcp", opts.listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	origin := "http://" + ln.Addr().String()
	wsURL := "ws://" + ln.Addr().String() + "/sparrow/ws"

	owner, member, bootstrap := token(), token(), token()
	_, tk, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	tickets := &web.Tickets{Key: tk, Audience: wsURL}
	store, err := admin.OpenStore(filepath.Join(dir, "hub"))
	if err != nil {
		return err
	}
	h, err := hub.New(hub.Options{
		Store:          store,
		Bootstrap:      []hub.Credential{{Token: bootstrap, Principal: "user:bootstrap"}},
		Authenticate:   ticketAuth(tickets),
		Keys:           true,
		Web:            true,
		ConnectTimeout: 3 * time.Second,
		Logger:         log,
	})
	if err != nil {
		return err
	}
	defer h.Close(2 * time.Second)
	connect := func(dial context.Context, n *node.Node, trusted bool) error {
		c, s := mem.Pipe(mem.Options{})
		// The hub serves a connection for as long as devhub runs, not as
		// long as the dial's context.
		go h.ServeConn(ctx, s)
		return n.Connect(dial, c, trusted)
	}

	c, ctlKey, err := writeConfig(dir, dbURL, opts.bun)
	if err != nil {
		return err
	}
	if err := defineSlice(ctx, connect, bootstrap, ctlKey.Principal()); err != nil {
		return err
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ready, served := make(chan *serve.Server, 1), make(chan error, 1)
	go func() {
		served <- serve.Run(sctx, serve.Options{Config: c, Version: "devhub", Connect: connect, Log: log,
			Hub:   slicectl.Options{ConfirmWithin: 2 * time.Second, Timeout: 3 * time.Second, Retry: 50 * time.Millisecond},
			Ready: func(s *serve.Server) { ready <- s }})
	}()
	var srv *serve.Server
	select {
	case srv = <-ready:
	case err := <-served:
		return fmt.Errorf("magpie serve: %w", err)
	case <-time.After(30 * time.Second):
		return errors.New("magpie serve did not link within 30 s")
	}
	defer func() {
		cancel()
		select {
		case <-served:
		case <-time.After(5 * time.Second):
		}
	}()
	if err := seedIssues(sctx, srv.Parts()); err != nil {
		return err
	}
	if err := startDemo(sctx, srv.Parts().Sources, log); err != nil {
		return err
	}
	if err := declareDemoApp(sctx, connect, tickets); err != nil {
		return err
	}

	ws, err := web.NewServer(web.ServerOptions{Tickets: tickets, Host: h, Logger: log,
		Endpoints: web.Endpoints{WebSocket: wsURL},
		Auth: &web.StaticTokens{Tokens: []web.StaticToken{
			{Token: owner, Principal: ownerPrincipal, Groups: []string{adminGroup}},
			{Token: member, Principal: memberPrincipal, Groups: []string{memberGroup}},
		}},
		Modules: &web.ModuleDir{Dir: filepath.Join(dir, "modules")}})
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/sparrow/ws", h.WebSocketHandler(func(*http.Request) bool { return true }))
	ws.Mount(mux)
	if dist != nil {
		mux.Handle("/", static(dist))
	}
	hs := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	defer func() {
		c, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		_ = hs.Shutdown(c)
	}()

	if opts.ready != nil {
		opts.ready(Info{URL: origin + "/", Owner: owner, Member: member, Config: desktopConfig(origin, owner)})
	}
	select {
	case <-ctx.Done():
	case err := <-served:
		if err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("magpie serve: %w", err)
		}
	}
	return nil
}

const (
	adminGroup  = "group:admin"
	memberGroup = "group:member"
)

// writeConfig writes the files of a server config in dir and returns it
// with the controller's key.
func writeConfig(dir, dbURL, bun string) (*config.Server, *keyauth.Key, error) {
	secrets := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		return nil, nil, err
	}
	write := func(name, v string) (string, error) {
		p := filepath.Join(secrets, name)
		return p, os.WriteFile(p, []byte(v+"\n"), 0o600)
	}
	keyFile, err := write("seal.key", seal.Generate())
	if err != nil {
		return nil, nil, err
	}
	urlFile, err := write("database-url", dbURL)
	if err != nil {
		return nil, nil, err
	}
	ctlKey, err := keyauth.LoadOrCreate(filepath.Join(secrets, "controller.key"))
	if err != nil {
		return nil, nil, err
	}
	c := &config.Server{DataDir: dir, SecretKeyFile: keyFile, Database: config.Database{URLFile: urlFile},
		Hub:    config.Hub{Slice: config.DefaultSlice, Link: "sparrow://node?url=wss://devhub.invalid/sparrow/ws&id=magpie", KeyFile: filepath.Join(secrets, "controller.key"), LinkCredentialFile: filepath.Join(secrets, "link-credential")},
		Access: config.Access{Admins: []string{adminGroup}, Members: []string{memberGroup}}, Documents: config.Docs{Bun: bun}}
	return c, ctlKey, nil
}

// defineSlice gives the hub the slice magpie and its controller the right
// to manage it, as the hub's administrator would.
func defineSlice(ctx context.Context, connect func(context.Context, *node.Node, bool) error, bootstrap, controller string) error {
	n := node.New(node.Options{Auth: &wire.Auth{Scheme: "bearer", Credentials: cbor.AppendText(nil, bootstrap)}})
	if err := connect(ctx, n, false); err != nil {
		return err
	}
	defer n.Close()
	ac, err := admin.NewClient(n.Session(), "")
	if err != nil {
		return err
	}
	snap, err := ac.Get(ctx)
	if err != nil {
		return err
	}
	cfg := admin.EmptyConfig()
	if snap.Config != nil {
		cfg = snap.Config
	}
	cfg.Slices = map[string]*admin.Slice{config.DefaultSlice: {Scope: []string{config.DefaultSlice + ".*"}}}
	cfg.Grants = append(cfg.Grants, admin.Grant{Principal: controller, Target: adminiface.SliceFacetPrefix + config.DefaultSlice, Level: admin.LevelManage})
	rev, err := ac.Commit(ctx, snap.Revision, cfg, 5000)
	if err != nil {
		return err
	}
	return ac.Confirm(ctx, rev)
}

// freshDatabase creates a database on the server and returns its URL and
// the function that drops it.
func freshDatabase(ctx context.Context, server string) (string, func(), error) {
	u, err := url.Parse(server)
	if err != nil {
		return "", nil, fmt.Errorf("the Postgres address: %w", err)
	}
	conn, err := pgx.Connect(ctx, server)
	if err != nil {
		return "", nil, fmt.Errorf("cannot reach Postgres at %s (is make pg-up running?): %w", u.Redacted(), err)
	}
	name := "magpie_devhub_" + token()[:12]
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		conn.Close(ctx)
		return "", nil, err
	}
	db := *u
	db.Path = "/" + name
	return db.String(), func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = conn.Exec(c, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		conn.Close(c)
	}, nil
}

// ticketAuth accepts a Web Profile ticket in Hello as ["bearer", ticket].
func ticketAuth(t *web.Tickets) func(context.Context, *wire.Hello) (hub.Actor, error) {
	return func(_ context.Context, h *wire.Hello) (hub.Actor, error) {
		if h.Auth == nil || h.Auth.Scheme != "bearer" {
			return hub.Actor{}, &session.Error{Code: status.Unauthenticated, Message: "sign in first"}
		}
		tok, err := cbor.NewDecoder(h.Auth.Credentials).Text()
		if err != nil {
			return hub.Actor{}, &session.Error{Code: status.Unauthenticated, Message: "a ticket is a text string"}
		}
		c, err := t.Verify(tok)
		if err != nil {
			return hub.Actor{}, &session.Error{Code: status.Unauthenticated, Message: err.Error()}
		}
		return hub.Actor{Principal: c.Subject, Groups: c.Groups, LoginSession: c.LoginSession, Expires: c.SessionExpiresAt()}, nil
	}
}

// desktopConfig is what a desktop app's Go side gives its page
// (window.sparrowHost.HubConfig): here a remote hub, this one, signed in as
// the owner.
func desktopConfig(origin, token string) map[string]any {
	return map[string]any{
		"local":  map[string]any{"baseUrl": origin, "principal": "user:local"},
		"remote": map[string]any{"baseUrl": origin, "token": token, "name": "magpie devhub", "auth": "bearer"},
		"savedProfiles": []any{map[string]any{"id": "devhub", "name": "magpie devhub", "kind": "direct",
			"baseUrl": origin, "token": token, "auth": "bearer"}},
		"peers":           []any{},
		"routes":          []string{"direct"},
		"activeProfileId": "devhub",
		"configPath":      "(devhub)",
	}
}

// static serves a directory: index.html at /, never cached, and the rest
// revalidated.
func static(dir fs.FS) http.Handler {
	files := http.FileServerFS(dir)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			w.Header().Set("Cache-Control", "no-store")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}

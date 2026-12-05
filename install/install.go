// Package install is `magpie server install`: it checks the answers,
// then runs idempotent steps, one line each, so a second run changes
// nothing and a failed run can be run again. It joins a hub that exists:
// Magpie's slice is added to that hub by its administrator, or by this
// install when it is given the administrator's credential.
package install

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/client"
	"github.com/aiviarium/sparrow/go/names"
	"github.com/aiviarium/sparrow/go/node"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/release"
	"github.com/aiviarium/magpie/replica"
	"github.com/aiviarium/magpie/upgrade"
)

// Docker, units and the Bun that runs live documents.
const (
	PostgresImage  = "postgres:17-alpine"
	PostgresName   = "magpie-postgres"
	PostgresVolume = "magpie-pg"
	// DatabaseName is the database and its role.
	DatabaseName = "magpie"
	ServeUnit    = "magpie-serve.service"
	// HubUnit runs the hub of --own-hub.
	HubUnit = "magpie-hub.service"

	// BunVersion is the Bun the install puts in place: the one the
	// live documents' replica is built and tested with.
	BunVersion = replica.BunVersion
	// ReadyTimeout bounds each wait for a service to come up.
	ReadyTimeout = 2 * time.Minute
)

// Secret files, in the secrets directory.
const (
	sealKeyFile     = "seal.key"
	controllerFile  = "controller.key"
	linkCredFile    = "link-credential"
	DatabaseURLFile = "database-url"
	postgresPass    = "postgres-password"
)

// Layout is where an install puts its files; DefaultLayout is a server's.
type Layout struct {
	Etc, Data, Binary, Lib, UnitDir string
}

// DefaultLayout is the layout of a server.
func DefaultLayout() Layout {
	return Layout{Etc: filepath.Dir(config.ServerFile), Data: "/var/lib/magpie", Binary: "/usr/local/bin/magpie",
		Lib: "/usr/local/lib/magpie", UnitDir: "/etc/systemd/system"}
}

// ServerFile is server.json.
func (l Layout) ServerFile() string { return filepath.Join(l.Etc, "server.json") }

// Secrets is the secrets directory.
func (l Layout) Secrets() string { return filepath.Join(l.Data, "secrets") }

// Upgrade is the upgrader's layout of an install with this layout.
func (l Layout) Upgrade() upgrade.Layout {
	return upgrade.Layout{Binary: l.Binary, Previous: l.Binary + ".previous", Dir: filepath.Join(filepath.Dir(l.Data), "magpie-upgrade"),
		RequestDir: filepath.Join(l.Data, "upgrade-request"), ServerFile: l.ServerFile(), UnitDir: l.UnitDir, Socket: config.SocketPath}
}

// Bun is where Bun goes.
func (l Layout) Bun() string { return filepath.Join(l.Lib, "bun") }

// Answers are what the install needs to know: the flags of `magpie
// server install`.
type Answers struct {
	// Hub is the hub's sparrow://node link, with the pin of its
	// certificate (pin=) and id=magpie.
	Hub string
	// HubAdminToken is the file of a hub administrator's bearer token,
	// used once to add Magpie's slice to the hub's document when the
	// hub lacks it.
	HubAdminTokenFile string
	// DatabaseURLFile is a file holding the postgres:// URL of a
	// database that exists; without it the install runs Postgres in
	// Docker.
	DatabaseURLFile string
	// PostgresPort is the loopback port of that Postgres.
	PostgresPort int
	// NoLiveDocuments leaves Bun out: the live methods of documents
	// answer unavailable.
	NoLiveDocuments bool
	// IssuerID names the groups that administer and use Magpie when
	// AdminGroups and MemberGroups are not given: group:admin@ISSUER
	// and group:member@ISSUER.
	IssuerID                  string
	AdminGroups, MemberGroups []string

	// OwnHub installs a hub here, from Sparrow's newest release that
	// suits this Magpie, instead of joining one.
	OwnHub bool
	// Host is the name people reach this server at: the hub's and the
	// sign-in's certificates are for it.
	Host string
	// HubPort is the hub's port (default 4443); SignInPort the
	// sign-in's (default 8443).
	HubPort, SignInPort int
	// TLSCert and TLSKey are the operator's certificate and key for the
	// hub and the sign-in; without them both make their own.
	TLSCert, TLSKey string
	// SignIn serves Magpie's own sign-in when joining a hub, for the
	// hub to trust; with OwnHub it is on unless NoSignIn.
	SignIn bool
	// Redirects are redirects besides loopback ones that the sign-in's
	// client accepts, such as a web client's origin.
	Redirects []string
	// NoSignIn leaves Magpie's own sign-in off; OIDCIssuer is then the
	// issuer the hub trusts instead, named IssuerID.
	NoSignIn   bool
	OIDCIssuer string
	// SparrowURL is a mirror of Sparrow's releases, URL/latest and
	// URL/<tag>/<file>, for a server without GitHub (default: GitHub).
	SparrowURL string
}

// Defaults fills in what has a default.
func (a *Answers) Defaults() {
	if a.PostgresPort == 0 {
		a.PostgresPort = 5434
	}
	if a.OwnHub && a.HubPort == 0 {
		a.HubPort = 4443
	}
	if a.signIn() {
		if a.SignInPort == 0 {
			a.SignInPort = 8443
		}
		if a.IssuerID == "" {
			a.IssuerID = a.Host
		}
	}
	if a.IssuerID != "" {
		if len(a.AdminGroups) == 0 {
			a.AdminGroups = []string{names.IssuerGroup(a.IssuerID, "admin")}
		}
		if len(a.MemberGroups) == 0 {
			a.MemberGroups = []string{names.IssuerGroup(a.IssuerID, "member")}
		}
	}
}

// Postgres reports whether the install runs Postgres in Docker.
func (a *Answers) Postgres() bool { return a.DatabaseURLFile == "" }

// Options configure an install.
type Options struct {
	Answers Answers
	// Plan only prints what would be done.
	Plan bool
	Out  io.Writer
	// Version is this binary's.
	Version string
	// Executable is the binary to install (default: this one).
	Executable string
	// Layout is where files go (default DefaultLayout).
	Layout *Layout
	// System runs commands (default Exec).
	System System
	// IDs is the uid and gid of the magpie account (default: look it up).
	IDs func() (uid, gid int, err error)
	// Connect connects a node to the hub (default: dial the link).
	Connect func(ctx context.Context, n *node.Node) error
	// Download fetches a URL (default: HTTPS GET).
	Download func(ctx context.Context, url string) ([]byte, error)
	// Linked reports the server's state once it runs (default: ask the
	// local socket).
	Linked func(ctx context.Context) (*Status, error)
	// Sparrow is where Sparrow's releases come from (default GitHub).
	Sparrow *release.Source
	// Invite makes the first administrator's invite (default: ask the
	// local socket).
	Invite func(ctx context.Context) (string, time.Time, error)

	// root is the owner of root's directories (tests run unprivileged).
	root *[2]int
}

type step struct {
	name, plan string
	do         func(ctx context.Context) (string, error)
}

// Installer is one run.
type Installer struct {
	o    Options
	a    Answers
	l    Layout
	link *client.NodeLink
	sys  System
	out  io.Writer

	binaryChanged, unitsChanged, hubChanged bool
	// hubPin is the own hub's hex SPKI pin, read from its addr file.
	hubPin, hubAddress string
	spSrc              *release.Source
}

// Problem is something to fix before the install can run.
type Problem struct {
	What string `json:"what"`
	Fix  string `json:"fix"`
}

// ProblemsError lists every problem.
type ProblemsError []Problem

func (p ProblemsError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d problem(s) to fix first:", len(p))
	for _, x := range p {
		fmt.Fprintf(&b, "\n  - %s\n    fix: %s", x.What, x.Fix)
	}
	return b.String()
}

// Run installs, or prints the plan.
func Run(ctx context.Context, o Options) error {
	i := &Installer{o: o, a: o.Answers, sys: o.System, out: o.Out}
	if i.sys == nil {
		i.sys = Exec{}
	}
	if i.out == nil {
		i.out = io.Discard
	}
	i.l = DefaultLayout()
	if o.Layout != nil {
		i.l = *o.Layout
	}
	i.a.Defaults()
	if err := i.check(); err != nil {
		return err
	}
	steps := i.steps()
	if o.Plan {
		i.printPlan(steps)
		return nil
	}
	start := time.Now()
	fmt.Fprintf(i.out, "Installing Magpie %s.\n", o.Version)
	for n, s := range steps {
		t := time.Now()
		fmt.Fprintf(i.out, "[%2d/%d] %-22s ", n+1, len(steps), s.name)
		detail, err := s.do(ctx)
		if err != nil {
			fmt.Fprintln(i.out, "FAILED")
			return fmt.Errorf("%s: %w\nThe steps are safe to run again: fix the cause and rerun `magpie server install` with the same answers", s.name, err)
		}
		fmt.Fprintf(i.out, "%s (%s)\n", detail, round(time.Since(t)))
	}
	fmt.Fprintf(i.out, "\nMagpie is installed (%s). Its state: magpie server status\n", round(time.Since(start)))
	if i.a.OwnHub {
		i.printLogin()
	} else if i.a.signIn() {
		i.printIssuer()
	}
	return nil
}

func round(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%d ms", d.Milliseconds())
	}
	return d.Round(100 * time.Millisecond).String()
}

// check lists every problem with the answers.
func (i *Installer) check() error {
	var probs ProblemsError
	add := func(what, fix string) { probs = append(probs, Problem{what, fix}) }
	if i.a.OwnHub {
		i.checkOwnHub(add)
	} else if i.a.Hub == "" {
		add("no hub to join", "pass --hub LINK, the hub's sparrow://node link with id=magpie and pin=")
	} else if l, err := client.ParseNodeLink(i.a.Hub); err != nil {
		add("--hub: "+err.Error(), "pass the hub's sparrow://node link with url=, id=magpie and pin=")
	} else if l.Pin == "" {
		add("the hub link has no pin=", "ask the hub's administrator for the link with the pin of its certificate")
	} else {
		i.link = l
	}
	if i.a.signIn() {
		i.checkSignIn(add)
	}
	for _, g := range append(append([]string{}, i.a.AdminGroups...), i.a.MemberGroups...) {
		if !strings.HasPrefix(g, "group:") || !names.IsPrincipal(g) {
			add(fmt.Sprintf("%q is not a group", g), "name groups group:NAME@ISSUER")
		}
	}
	if i.a.PostgresPort < 1 || i.a.PostgresPort > 65535 {
		add(fmt.Sprintf("%d is not a port", i.a.PostgresPort), "pass --postgres-port with a free port on 127.0.0.1")
	}
	if i.a.DatabaseURLFile != "" {
		if _, err := config.ReadSecret(i.a.DatabaseURLFile); err != nil {
			add("--database-url-file: "+err.Error(), "pass a file that holds the database's postgres:// URL")
		}
	}
	if i.a.HubAdminTokenFile != "" {
		if _, err := config.ReadSecret(i.a.HubAdminTokenFile); err != nil {
			add("--hub-admin-token-file: "+err.Error(), "pass a file that holds a hub administrator's bearer token")
		}
	}
	if len(probs) > 0 {
		return probs
	}
	return nil
}

func (i *Installer) printPlan(steps []step) {
	fmt.Fprintf(i.out, "Magpie %s would be installed with:\n\n", i.o.Version)
	if i.a.OwnHub {
		fmt.Fprintf(i.out, "  hub        installed here, %s:%d\n", i.a.Host, i.a.HubPort)
		if i.a.signIn() {
			fmt.Fprintf(i.out, "  sign-in    Magpie's own, %s\n", i.a.signInIssuer())
		}
	} else {
		fmt.Fprintf(i.out, "  hub        %s\n", i.link.URL)
		if i.a.signIn() {
			fmt.Fprintf(i.out, "  sign-in    Magpie's own, %s, for the hub to trust\n", i.a.signInIssuer())
		}
	}
	if i.a.Postgres() {
		fmt.Fprintf(i.out, "  postgres   127.0.0.1:%d, in Docker\n", i.a.PostgresPort)
	} else {
		fmt.Fprintf(i.out, "  postgres   the database of %s\n", i.a.DatabaseURLFile)
	}
	fmt.Fprintf(i.out, "  data       %s, config %s\n\n", i.l.Data, i.l.Etc)
	fmt.Fprintln(i.out, "Steps (each is skipped when already done):")
	for n, s := range steps {
		fmt.Fprintf(i.out, "  %2d. %-22s %s\n", n+1, s.name, s.plan)
	}
}

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiviarium/magpie/backup"
	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/install"
	"github.com/aiviarium/magpie/pg"
)

// list is a flag that may be given more than once.
type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func runServerInstall(ctx context.Context, e *Env, args []string) error {
	var target string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		target, args = args[0], args[1:]
	}
	fs := flags(e, "server install")
	var a install.Answers
	plan := fs.Bool("plan", false, "print what would be done and change nothing")
	yes := fs.Bool("yes", false, "take the defaults and ask nothing")
	fs.StringVar(&a.Hub, "hub", "", "the hub to join: its sparrow://node link, with id=magpie and pin=")
	fs.StringVar(&a.HubAdminTokenFile, "hub-admin-token-file", "", "a file with a hub administrator's bearer token, used once to add slice magpie to the hub's document when it lacks it")
	fs.StringVar(&a.DatabaseURLFile, "database-url-file", "", "a file with the postgres:// URL of a database that exists, readable by the magpie account; without it Postgres runs in Docker")
	fs.IntVar(&a.PostgresPort, "postgres-port", 0, "the loopback port of that Postgres (default 5434)")
	fs.BoolVar(&a.NoLiveDocuments, "no-live-documents", false, "do not install Bun: the live methods of documents answer unavailable")
	fs.StringVar(&a.IssuerID, "issuer-id", "", "the issuer whose groups admin and member administer and use Magpie, unless --admin-group and --member-group are given")
	fs.BoolVar(&a.OwnHub, "own-hub", false, "install a Sparrow hub here, from its newest release that suits this Magpie, instead of joining one")
	fs.BoolVar(&a.SignIn, "sign-in", false, "with --hub: serve Magpie's own sign-in here too, for the hub to trust (on by default with --own-hub)")
	fs.StringVar(&a.Host, "host", "", "with --own-hub or --sign-in: the DNS name or address people reach this server at")
	fs.IntVar(&a.HubPort, "hub-port", 0, "with --own-hub: the hub's port (default 4443)")
	fs.IntVar(&a.SignInPort, "sign-in-port", 0, "with --own-hub or --sign-in: the port of Magpie's own sign-in (default 8443)")
	fs.StringVar(&a.TLSCert, "tls-cert", "", "with --own-hub or --sign-in: a certificate for --host, for the hub and the sign-in; without it they make their own")
	fs.StringVar(&a.TLSKey, "tls-key", "", "the key of --tls-cert")
	fs.BoolVar(&a.NoSignIn, "no-sign-in", false, "with --own-hub: leave Magpie's own sign-in off and trust --oidc-issuer instead")
	fs.StringVar(&a.OIDCIssuer, "oidc-issuer", "", "with --own-hub --no-sign-in: the OpenID issuer the hub trusts, named --issuer-id")
	fs.StringVar(&a.SparrowURL, "sparrow-url", "", "with --own-hub: a mirror of Sparrow's releases (URL/latest, URL/TAG/FILE) for a server without GitHub")
	var admins, members, redirects list
	fs.Var(&redirects, "redirect", "with the sign-in: a redirect besides loopback ones that people may sign in to, such as a web client's https://HOST:PORT/; repeatable")
	fs.Var(&admins, "admin-group", "a group that administers Magpie, group:NAME@ISSUER; repeatable")
	fs.Var(&members, "member-group", "a group that uses Magpie, group:NAME@ISSUER; repeatable")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case fs.NArg() == 1 && target == "":
		target = fs.Arg(0)
	case fs.NArg() > 0:
		fmt.Fprintf(fs.Output(), "magpie server install: unexpected %q\n", fs.Arg(0))
		return errUsage
	}
	a.AdminGroups, a.MemberGroups, a.Redirects = admins, members, redirects
	if target != "" {
		if !strings.Contains(target, "@") {
			target = "root@" + target
		}
		err := install.InstallRemote(ctx, install.RemoteOptions{Target: target, Answers: a, Yes: *yes, Plan: *plan, Out: e.Stdout, Version: e.Version})
		if install.IsUsage(err) {
			fmt.Fprintln(e.Stderr, "magpie:", err)
			return errUsage
		}
		return err
	}
	if !*plan && os.Geteuid() != 0 {
		return errors.New("installing a server needs root: run it with sudo")
	}
	return install.Run(ctx, install.Options{Answers: a, Plan: *plan, Out: e.Stdout, Version: e.Version})
}

func runServerStatus(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "server status")
	socket := fs.String("socket", config.SocketPath, "magpie serve's local socket")
	asJSON := fs.Bool("json", false, "print the status as JSON")
	if err := parse(fs, args); err != nil {
		return err
	}
	s, err := install.Fetch(ctx, *socket)
	if err != nil {
		return err
	}
	if *asJSON {
		b, err := json.MarshalIndent(s, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(e.Stdout, string(b))
		return nil
	}
	fmt.Fprintf(e.Stdout, "version     %s\nstore       migration %d\n", s.Version, s.Migration)
	if s.Linked {
		fmt.Fprintf(e.Stdout, "hub         linked since %s, slice %s at revision %d\n", s.Since.Local().Format("2006-01-02 15:04:05"), s.Slice, s.Revision)
	} else {
		fmt.Fprintf(e.Stdout, "hub         NOT linked: %s\n", s.Problem)
	}
	fmt.Fprintf(e.Stdout, "controller  %s\n", s.Controller)
	if s.Documents != "" {
		fmt.Fprintf(e.Stdout, "documents   live documents are off: %s\n", s.Documents)
	} else {
		fmt.Fprintf(e.Stdout, "documents   live\n")
	}
	return nil
}

// openBackup opens the database side of a backup or restore, and closes it.
// Tests replace it.
var openBackup = func(ctx context.Context, url, dir string) (backup.Store, func(), error) {
	st, err := pg.OpenBackup(ctx, url, dir)
	if err != nil {
		return nil, nil, err
	}
	return st, st.Close, nil
}

// backupStore opens what a backup reads of the install of server.json at cfgPath.
func backupStore(ctx context.Context, cfgPath string) (*config.Server, backup.Store, func(), error) {
	c, err := config.ReadServer(cfgPath)
	if err != nil {
		return nil, nil, nil, err
	}
	url, err := config.ReadSecret(c.Database.URLFile)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the database URL: %w", err)
	}
	st, close, err := openBackup(ctx, url, filepath.Join(c.DataDir, "blobs"))
	if err != nil {
		return nil, nil, nil, err
	}
	return c, st, close, nil
}

func runServerBackup(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "server backup")
	out := fs.String("out", "", "write it here instead of the backups folder")
	cfgPath := fs.String("config", config.ServerFile, "server.json")
	if err := parse(fs, args); err != nil {
		return err
	}
	c, st, close, err := backupStore(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer close()
	info, err := backup.Create(ctx, backup.Options{Config: c, Store: st, Version: e.Version, Schema: pg.NewestSchema(), System: install.Exec{}}, *out)
	if err != nil {
		return err
	}
	path := *out
	if path == "" {
		path = filepath.Join(c.DataDir, "backups", info.Name)
	}
	fmt.Fprintf(e.Stdout, "%s\n%d bytes\n", path, info.Size)
	return nil
}

func runServerRestore(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "server restore")
	force := fs.Bool("force", false, "restore even when this install holds data")
	cfgPath := fs.String("config", config.ServerFile, "server.json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(e.Stderr, "magpie server restore: name one backup")
		return errUsage
	}
	path := fs.Arg(0)
	if os.Geteuid() != 0 {
		return errors.New("restoring a server needs root: run it with sudo")
	}
	c, st, close, err := backupStore(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer close()
	return backup.Restore(ctx, backup.Options{Config: c, Store: st, Version: e.Version, Schema: pg.NewestSchema(), System: install.Exec{}}, path, *force)
}

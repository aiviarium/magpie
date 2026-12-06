package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/transport/pipe"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/backup"
	"github.com/aiviarium/magpie/backups"
	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/hubclient"
	"github.com/aiviarium/magpie/install"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/pg"
	"github.com/aiviarium/magpie/release"
	"github.com/aiviarium/magpie/upgrade"
	"github.com/aiviarium/magpie/upgrade/apply"
)

func runLogin(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "login")
	hub := fs.String("hub", "", "the hub's https:// origin, such as https://hub.example.test:4443; kept for later commands")
	pin := fs.String("pin", "", "the hex SHA-256 of the hub's public key, which `magpie server install --own-hub` prints")
	caPin := fs.String("sign-in-ca-pin", "", "the hex SHA-256 of the public key of the CA of Magpie's own sign-in, which the install prints")
	device := fs.Bool("device", false, "sign in with a code on another device, for a machine without a browser")
	if err := parse(fs, args); err != nil {
		return err
	}
	c, err := hubclient.LoadConfig()
	if err != nil && !errors.Is(err, hubclient.ErrNoHub) && *hub == "" {
		return err
	}
	if *hub != "" {
		c = hubclient.Config{Hub: strings.TrimRight(*hub, "/"), Pin: *pin, SignInCAPin: *caPin}
		if err := c.Check(); err != nil {
			return err
		}
	} else if c.Hub == "" {
		return hubclient.ErrNoHub
	}
	h, err := hubclient.New(c)
	if err != nil {
		return err
	}
	h.Version = e.Version
	h.Out = e.Stderr
	if err := h.Login(ctx, *device); err != nil {
		return err
	}
	if *hub != "" {
		if err := hubclient.SaveConfig(c); err != nil {
			return err
		}
	}
	fmt.Fprintf(e.Stdout, "Signed in to %s.\n", c.Hub)
	return nil
}

func runLogout(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "logout")
	if err := parse(fs, args); err != nil {
		return err
	}
	c, err := hubclient.LoadConfig()
	if err != nil {
		return err
	}
	h, err := hubclient.New(c)
	if err != nil {
		return err
	}
	if err := h.Logout(ctx); err != nil {
		return err
	}
	fmt.Fprintf(e.Stdout, "Signed out of %s.\n", c.Hub)
	return nil
}

// peer is a session that reaches magpie.server: the hub's, signed in, or
// magpie serve's local socket.
type peer struct {
	s     *session.Session
	close func()
}

func dialPeer(ctx context.Context, e *Env, local bool, socket string) (*peer, error) {
	if local {
		conn, err := pipe.DialUnix(ctx, socket, nil)
		if err != nil {
			return nil, fmt.Errorf("magpie serve is not running (%s): %w", socket, err)
		}
		n := node.New(node.Options{})
		if err := n.Connect(ctx, conn, false); err != nil {
			return nil, err
		}
		return checked(e, &peer{s: n.Session(), close: n.Close})
	}
	c, err := hubclient.LoadConfig()
	if err != nil {
		return nil, err
	}
	h, err := hubclient.New(c)
	if err != nil {
		return nil, err
	}
	h.Version, h.Out = e.Version, e.Stderr
	conn, err := h.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return checked(e, &peer{s: conn.Session, close: conn.Close})
}

// checked is p once the server's interfaces suit this command line.
func checked(e *Env, p *peer) (*peer, error) {
	if err := checkServer(e, p.s); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

func (p *peer) call(ctx context.Context, method string, in any) (any, *sval.Types, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := hubclient.Call(ctx, p.s, "magpie.server", method, in)
	if err != nil {
		return nil, nil, err
	}
	return out, sval.New(p.s.PeerFacet("magpie.server")), nil
}

// serverCmd is the flag set of a command that calls magpie.server.
func serverCmd(e *Env, name string) (*flag.FlagSet, *bool, *string) {
	f := flags(e, name)
	local := f.Bool("local", false, "call magpie serve over its local socket, as root or the magpie account on the server, instead of the hub")
	socket := f.String("socket", config.SocketPath, "the local socket")
	return f, local, socket
}

func printInfo(e *Env, t *sval.Types, out any) error {
	m, err := t.Fields("ServerInfo", out)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.Stdout, "version       %v (%v/%v)\n", m["version"], m["os"], m["arch"])
	r, _ := t.Fields("ReleaseCheck", m["release"])
	switch {
	case r["problem"] != nil:
		fmt.Fprintf(e.Stdout, "release       the check failed: %v\n", r["problem"])
	case r["latest"] == nil:
		fmt.Fprintf(e.Stdout, "release       not checked yet\n")
	case r["newer"] == true:
		fmt.Fprintf(e.Stdout, "release       %v is newer: magpie server upgrade\n", r["latest"])
	default:
		fmt.Fprintf(e.Stdout, "release       %v, up to date\n", r["latest"])
	}
	if bs, _ := r["blockers"].([]any); len(bs) > 0 {
		for _, b := range bs {
			bm, _ := t.Fields("ReleaseBlocker", b)
			fmt.Fprintf(e.Stdout, "  blocker     %v\n", bm["message"])
		}
	}
	fmt.Fprintf(e.Stdout, "auto-upgrade  %v\n", map[bool]string{true: "on", false: "off"}[m["autoUpgrade"] == true])
	if u, err := t.Fields("Upgrade", m["upgrade"]); err == nil && m["upgrade"] != nil {
		fmt.Fprintf(e.Stdout, "last upgrade  %v → %v: %s", u["from"], u["to"], t.EnumName(u["state"]))
		if u["message"] != nil {
			fmt.Fprintf(e.Stdout, " (%v)", u["message"])
		}
		fmt.Fprintln(e.Stdout)
	}
	if m["canUpgrade"] != true {
		fmt.Fprintln(e.Stdout, "upgrades      not set up: run `magpie server install` again with this version")
	}
	return nil
}

func runServerCheckRelease(ctx context.Context, e *Env, args []string) error {
	f, local, socket := serverCmd(e, "server check-release")
	if err := parse(f, args); err != nil {
		return err
	}
	p, err := dialPeer(ctx, e, *local, *socket)
	if err != nil {
		return err
	}
	defer p.close()
	out, t, err := p.call(ctx, "Server.checkRelease", nil)
	if err != nil {
		return err
	}
	return printInfo(e, t, out)
}

func runServerSetAutoUpgrade(ctx context.Context, e *Env, args []string) error {
	f, local, socket := serverCmd(e, "server set-auto-upgrade")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 1 || (f.Arg(0) != "on" && f.Arg(0) != "off") {
		fmt.Fprintln(e.Stderr, "magpie server set-auto-upgrade: say on or off")
		return errUsage
	}
	p, err := dialPeer(ctx, e, *local, *socket)
	if err != nil {
		return err
	}
	defer p.close()
	out, t, err := p.call(ctx, "Server.setAutoUpgrade", f.Arg(0) == "on")
	if err != nil {
		return err
	}
	return printInfo(e, t, out)
}

func runServerUpgrade(ctx context.Context, e *Env, args []string) error {
	f, local, socket := serverCmd(e, "server upgrade")
	version := f.String("version", "", "the release to move to, such as 0.2.1; older ones too (default: the newest)")
	force := f.Bool("force", false, "upgrade even when the release has blockers")
	if err := parse(f, args); err != nil {
		return err
	}
	p, err := dialPeer(ctx, e, *local, *socket)
	if err != nil {
		return err
	}
	defer p.close()
	t := sval.New(p.s.PeerFacet("magpie.server"))
	in := map[string]any{}
	if *version != "" {
		in["version"] = *version
	}
	if *force {
		in["force"] = true
	}
	arg, err := t.Struct("UpgradeRequest", in)
	if err != nil {
		return err
	}
	out, _, err := p.call(ctx, "Server.upgrade", arg)
	if err != nil {
		return err
	}
	ref, _ := t.Fields("JobRef", out)
	id, _ := ref["id"].(value.UUID)
	fmt.Fprintf(e.Stdout, "The upgrade runs as job %x. The server restarts on the new version and rolls back if it does not come up.\nIts outcome: magpie server check-release\n", id[:])
	return nil
}

// runServerUpgradeApply is the upgrade unit's: it takes magpie serve's
// request and does it as root: an upgrade, or a backup or restore the
// magpie.server facet asked for.
func runServerUpgradeApply(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "server upgrade-apply")
	if err := parse(fs, args); err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return errors.New("the upgrade runs as root, from " + upgrade.UpgradeUnit)
	}
	ch := upgrade.DefaultChannel()
	req, err := ch.Take()
	if err != nil {
		return err
	}
	ch.Withdraw() // the path unit fires again while the request is there
	l := ch.L
	switch req.What() {
	case upgrade.ActionBackup:
		return backupApply(ctx, e, l, req)
	case upgrade.ActionRestore:
		return restoreApply(ctx, e, l, req)
	}
	c, err := config.ReadServer(l.ServerFile)
	if err != nil {
		return err
	}
	src := release.Source{Repo: c.Release.Repo, URL: c.Release.URL, Warn: func(msg string) { fmt.Fprintln(e.Stderr, "warning:", msg) }}
	st, err := apply.Apply(ctx, apply.Options{Layout: l, Source: src, Version: strings.TrimPrefix(e.Version, "v"), Request: req,
		Database: apply.ManagedDatabase(l.ServerFile), Log: func(level, text string) { fmt.Fprintf(e.Stderr, "%s: %s\n", level, text) }})
	if err != nil {
		return err
	}
	fmt.Fprintf(e.Stdout, "%s: %s\n", st.State, st.Message)
	return nil
}

// backupApply writes a backup the magpie.server facet asked for, and
// records how it went for it to read.
func backupApply(ctx context.Context, e *Env, l upgrade.Layout, req upgrade.Request) error {
	st := upgrade.State{ID: req.ID, Action: upgrade.ActionBackup, State: upgrade.Running, At: time.Now().UTC()}
	_ = upgrade.WriteState(l, st)
	info, err := serverBackup(ctx, l.ServerFile, e.Version)
	st.At = time.Now().UTC()
	if err != nil {
		st.State, st.Message = upgrade.Failed, err.Error()
	} else {
		st.State, st.Message = upgrade.Done, fmt.Sprintf("wrote %s (%d bytes)", info.Name, info.Size)
		st.Backup = &upgrade.Backup{Name: info.Name, Size: info.Size, CreatedAt: info.CreatedAt}
	}
	if werr := upgrade.WriteState(l, st); werr != nil {
		return errors.Join(err, werr)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(e.Stdout, st.Message)
	return nil
}

// restoreApply puts a backup back the magpie.server facet asked for. The
// state says restarting before the server is stopped, so the call that
// follows it ends, and done once the server is healthy again.
func restoreApply(ctx context.Context, e *Env, l upgrade.Layout, req upgrade.Request) error {
	st := upgrade.State{ID: req.ID, Action: upgrade.ActionRestore, State: upgrade.Running, At: time.Now().UTC()}
	_ = upgrade.WriteState(l, st)
	err := func() error {
		c, store, close, err := backupStore(ctx, l.ServerFile)
		if err != nil {
			return err
		}
		defer close()
		path := filepath.Join(c.DataDir, "backups", req.Backup)
		found := false
		if list, err := backups.List(filepath.Dir(path)); err == nil {
			for _, b := range list {
				if b.Name == req.Backup {
					found = true
					st.Backup = &upgrade.Backup{Name: b.Name, Size: b.Size, CreatedAt: b.CreatedAt}
				}
			}
		}
		if !found {
			return fmt.Errorf("there is no backup %q in %s", req.Backup, filepath.Dir(path))
		}
		return backup.Restore(ctx, backup.Options{
			Config: c, Store: store, Version: e.Version, Schema: pg.NewestSchema(), System: install.Exec{}, Service: install.ServeUnit, Socket: l.Socket,
			OnStop: func() {
				st.State, st.At = upgrade.Restarting, time.Now().UTC()
				_ = upgrade.WriteState(l, st)
			},
		}, path, req.Force)
	}()
	st.At = time.Now().UTC()
	if err != nil {
		st.State, st.Message = upgrade.Failed, err.Error()
	} else {
		st.State, st.Message = upgrade.Done, "restored "+req.Backup
	}
	if werr := upgrade.WriteState(l, st); werr != nil {
		return errors.Join(err, werr)
	}
	return err
}

// serverBackup writes a backup of the install of server.json at cfgPath.
func serverBackup(ctx context.Context, cfgPath, version string) (backups.Info, error) {
	c, store, close, err := backupStore(ctx, cfgPath)
	if err != nil {
		return backups.Info{}, err
	}
	defer close()
	return backup.Create(ctx, backup.Options{Config: c, Store: store, Version: version, Schema: pg.NewestSchema(), System: install.Exec{}}, "")
}

// runServerRefresh brings the units and Bun in step with this binary.
func runServerRefresh(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "server refresh")
	if err := parse(fs, args); err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return errors.New("refreshing the units needs root: run it with sudo")
	}
	return install.Refresh(ctx, install.Options{Out: e.Stdout, Version: e.Version})
}

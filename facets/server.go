package facets

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/backups"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
	"github.com/aiviarium/magpie/release"
	"github.com/aiviarium/magpie/upgrade"
)

// Server is what magpie.server needs: the running version, the release
// source and the upgrade unit's channel (nil where it cannot upgrade,
// such as in tests and the dev host).
type Server struct {
	Version string
	Source  release.Source
	Upgrade *upgrade.Channel
	// BackupsDir is where `magpie server backup` writes, and what
	// Server.backups lists; empty when there is none to list.
	BackupsDir string

	// handled: the hub's facets and the local socket's share the job.
	handled sync.Once
}

// UpgradeKind is the job that asks the upgrade unit for an upgrade and
// follows it until the server restarts.
const UpgradeKind = "magpie.server.upgrade"

// RestoreKind is the job that asks the unit to restore a backup.
const RestoreKind = "magpie.server.restore"

// CheckEvery is how often the release source is read.
const CheckEvery = 6 * time.Hour

// Timeouts of an upgrade: for the upgrade unit to take the request, and
// for the whole of it.
const (
	UnitStartTimeout = 2 * time.Minute
	UpgradeTimeout   = 30 * time.Minute
	underWay         = time.Hour
	followEvery      = 250 * time.Millisecond
)

type serverFacet struct{ base }

func buildServer(d Deps) (*node.Facet, error) {
	if d.Server == nil {
		return nil, nil
	}
	f := &serverFacet{newBase(d, interfaces.Server, "magpie.server")}
	d.Server.handled.Do(func() {
		d.Platform.Jobs().Handle(UpgradeKind, api.JobHandlerFunc(f.upgradeJob), api.HandlerOptions{Once: true})
		d.Platform.Jobs().Handle(RestoreKind, api.JobHandlerFunc(f.restoreJob), api.HandlerOptions{Once: true})
	})
	return f.bind(interfaces.Server, "magpie.server", map[string]handler{
		"Server.status":         f.status,
		"Server.checkRelease":   f.checkRelease,
		"Server.setAutoUpgrade": f.setAutoUpgrade,
		"Server.upgrade":        f.upgrade,
		"Server.backup":         f.backup,
		"Server.backups":        f.backups,
		"Server.restore":        f.restore,
		"Server.downloadBackup": f.downloadBackup,
		"Server.uploadBackup":   f.uploadBackup,
	})
}

func (f *serverFacet) srv() *Server { return f.d.Server }

func fail(code status.Code, format string, args ...any) error {
	return session.Errorf(code, format, args...)
}

// blockers refuse an upgrade without force: a release whose manifest
// cannot be read, so nothing about it can be checked.
func (f *serverFacet) blockers(ctx context.Context, target string, c release.Check) []string {
	target = strings.TrimPrefix(target, "v")
	missing := ""
	if target == strings.TrimPrefix(c.Latest, "v") && len(c.Manifest) > 0 {
		_, missing = c.ReleaseManifest()
	} else if _, _, err := f.srv().Source.Manifest(ctx, "v"+target); err != nil {
		missing = err.Error()
	}
	if missing == "" {
		return nil
	}
	return []string{"Magpie " + target + " can't be checked: " + missing + ". Upgrade with force to go ahead without the check."}
}

func (f *serverFacet) info(ctx context.Context) (any, error) {
	st := f.d.Platform.Storage()
	c, err := release.LastCheck(ctx, st)
	if err != nil {
		return nil, err
	}
	v := f.srv().Version
	rel := map[string]any{"source": f.srv().Source.Name(), "newer": c.Newer(v), "latest": opt(strings.TrimPrefix(c.Latest, "v")), "notes": opt(c.Notes), "problem": opt(c.Problem)}
	if !c.Checked.IsZero() {
		rel["checkedAt"] = c.Checked
	}
	if c.Newer(v) {
		if bs := f.blockers(ctx, c.Latest, c); len(bs) > 0 {
			list := make([]any, len(bs))
			for i, b := range bs {
				list[i] = f.mustStruct("ReleaseBlocker", map[string]any{"message": b})
			}
			rel["blockers"] = list
		}
	}
	auto, err := release.AutoUpgrade(ctx, st)
	if err != nil {
		return nil, err
	}
	ch := f.srv().Upgrade
	info := map[string]any{"version": v, "os": runtime.GOOS, "arch": runtime.GOARCH, "release": f.mustStruct("ReleaseCheck", rel),
		"autoUpgrade": auto, "canUpgrade": ch != nil && ch.Installed()}
	if ch != nil {
		s, err := ch.State()
		if err != nil {
			return nil, err
		}
		if s != nil && (s.Action == "" || s.Action == upgrade.ActionUpgrade) {
			u := map[string]any{"id": s.ID, "state": f.t.Enum("UpgradeState." + s.State), "from": s.From, "to": s.To, "at": s.At, "message": opt(s.Message)}
			if id, err := hex.DecodeString(s.Job); err == nil && len(id) == 16 {
				u["job"] = value.UUID(id)
			}
			info["upgrade"] = f.mustStruct("Upgrade", u)
		}
	}
	return f.mustStruct("ServerInfo", info), nil
}

func (f *serverFacet) status(ctx context.Context, _ *session.ServerCall, _ caller) (any, error) {
	return f.info(ctx)
}

func (f *serverFacet) checkRelease(ctx context.Context, _ *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	ch, err := release.Look(ctx, f.d.Platform.Storage(), f.srv().Source, time.Now())
	if err != nil {
		return nil, err
	}
	if ch.Problem != "" {
		return nil, fail(status.Unavailable, "the release source did not answer: %s", ch.Problem)
	}
	return f.info(ctx)
}

func (f *serverFacet) setAutoUpgrade(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	on, _ := in.(bool)
	if err := release.SetAutoUpgrade(ctx, f.d.Platform.Storage(), on); err != nil {
		return nil, err
	}
	f.audit(ctx, c, "magpie.server.setAutoUpgrade", "server://magpie", api.Values{"on": on}, nil)
	return f.info(ctx)
}

// canStart refuses an upgrade without the unit, or while one is under way.
func (f *serverFacet) canStart() error {
	ch := f.srv().Upgrade
	if ch == nil || !ch.Installed() {
		return fail(status.FailedPrecondition, "this server has no upgrade unit; run `magpie server install` on it once")
	}
	s, err := ch.State()
	if err != nil {
		return err
	}
	if s != nil && !s.Ended() && time.Since(s.At) < underWay {
		return fail(status.FailedPrecondition, "an upgrade of the server is under way")
	}
	return nil
}

func (f *serverFacet) upgrade(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := f.input(call, "UpgradeRequest")
	if err != nil {
		return nil, err
	}
	version := sval.String(in, "version")
	force, _ := in["force"].(bool)
	if version != "" && !upgrade.ValidVersion(version) {
		return nil, invalid("%q is not a release's version, such as 0.2.1", version)
	}
	if err := f.canStart(); err != nil {
		return nil, err
	}
	st := f.d.Platform.Storage()
	target := version
	var chk release.Check
	if version == "" {
		if chk, err = release.Look(ctx, st, f.srv().Source, time.Now()); err != nil {
			return nil, err
		}
		switch {
		case chk.Problem != "":
			return nil, fail(status.Unavailable, "the release source did not answer: %s", chk.Problem)
		case !chk.Newer(f.srv().Version):
			return nil, fail(status.FailedPrecondition, "the server runs %s and the newest release is %s; name a version to go to another", f.srv().Version, chk.Latest)
		}
		target = chk.Latest
	} else if chk, err = release.LastCheck(ctx, st); err != nil {
		return nil, err
	}
	if bs := f.blockers(ctx, target, chk); len(bs) > 0 {
		if !force {
			return nil, fail(status.FailedPrecondition, "%s", strings.Join(bs, "\n"))
		}
		f.d.Log.Warn("upgrading with force past the release's blockers", "to", target, "by", c.Principal)
	}
	return f.enqueue(ctx, c.Principal, strings.TrimPrefix(target, "v"))
}

func (f *serverFacet) enqueue(ctx context.Context, by, version string) (any, error) {
	j, err := f.d.Platform.Jobs().Enqueue(ctx, api.NewJob{Kind: UpgradeKind, Subject: "server://magpie", MaxAttempts: 1, CreatedBy: by,
		Params: api.Values{"version": version, "by": by}})
	if err != nil {
		return nil, err
	}
	return f.mustStruct("JobRef", map[string]any{"id": value.UUID(j.ID), "kind": j.Kind, "subject": j.Subject}), nil
}

// upgradeJob asks the upgrade unit for the upgrade and copies its log
// into the job's until the server restarts.
func (f *serverFacet) upgradeJob(ctx context.Context, run api.JobRun) (api.Value, error) {
	job := run.Job()
	version, _ := job.Params["version"].(string)
	by, _ := job.Params["by"].(string)
	if err := f.canStart(); err != nil {
		return nil, err
	}
	ch := f.srv().Upgrade
	id := upgrade.NewID()
	if err := ch.Ask(upgrade.Request{ID: id, Version: version, Job: hex.EncodeToString(job.ID[:]), By: by}); err != nil {
		return nil, fail(status.FailedPrecondition, "%v", err)
	}
	logf := func(level, text string) { _ = run.Log(ctx, api.LogLine{Level: level, Text: text}) }
	logf("info", "asked the upgrade unit to upgrade the server")
	st, err := f.follow(ctx, ch, id, logf)
	if err != nil {
		return nil, err
	}
	return api.Values{"from": st.From, "to": st.To, "state": st.State}, nil
}

// follow waits for the unit's operation id to end, or to restart the
// server, copying its log, which logf may be nil to skip.
func (f *serverFacet) follow(ctx context.Context, ch *upgrade.Channel, id string, logf func(level, text string)) (*upgrade.State, error) {
	ctx, cancel := context.WithTimeout(ctx, UpgradeTimeout)
	defer cancel()
	started := time.Now()
	var offset int64
	tick := time.NewTicker(followEvery)
	defer tick.Stop()
	for {
		st, err := ch.State()
		if err != nil {
			return nil, err
		}
		mine := st != nil && st.ID == id
		if mine {
			lines, next, err := ch.Lines(offset)
			if err != nil {
				return nil, err
			}
			offset = next
			if logf != nil {
				for _, l := range lines {
					logf(l.Level, l.Text)
				}
			}
		}
		switch {
		case mine && (st.State == upgrade.Restarting || st.State == upgrade.Done):
			if st.State == upgrade.Restarting && logf != nil {
				logf("info", "the server restarts now; Server.status says how it came out")
			}
			return st, nil
		case mine && (st.State == upgrade.RolledBack || st.State == upgrade.Failed):
			return nil, fail(status.FailedPrecondition, "%s", st.Message)
		case !mine && time.Since(started) > UnitStartTimeout:
			ch.Withdraw()
			return nil, fail(status.Unavailable, "the unit did not start within %v; see `systemctl status %s` on the server", UnitStartTimeout, upgrade.UpgradeUnit)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

// backup asks the unit to write a backup and waits for it to end.
func (f *serverFacet) backup(ctx context.Context, _ *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	if err := f.canStart(); err != nil {
		return nil, err
	}
	ch := f.srv().Upgrade
	id := upgrade.NewID()
	if err := ch.Ask(upgrade.Request{ID: id, Action: upgrade.ActionBackup, By: c.Principal}); err != nil {
		return nil, fail(status.FailedPrecondition, "%v", err)
	}
	defer ch.Withdraw()
	st, err := f.follow(ctx, ch, id, nil)
	if err != nil {
		return nil, err
	}
	if st.Backup == nil {
		return nil, fail(status.Unavailable, "the unit wrote no backup")
	}
	return f.mustStruct("Backup", map[string]any{"name": st.Backup.Name, "size": uint64(st.Backup.Size), "createdAt": st.Backup.CreatedAt}), nil
}

// backupOut is a backup as the interface has it.
func (f *serverFacet) backupOut(b backups.Info) any {
	return f.mustStruct("Backup", map[string]any{"name": b.Name, "size": uint64(b.Size), "createdAt": b.CreatedAt})
}

// backups lists the backups in the server's folder, newest first.
func (f *serverFacet) backups(_ context.Context, _ *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	list, err := backups.List(f.srv().BackupsDir)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(list))
	for i, b := range list {
		out[i] = f.backupOut(b)
	}
	return out, nil
}

// restore asks the unit to put a backup back.
func (f *serverFacet) restore(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := call.Input()
	if err != nil {
		return nil, err
	}
	name, _ := in.(string)
	if name == "" {
		return nil, invalid("a restore names a backup")
	}
	if _, err := f.backupNamed(name); err != nil {
		return nil, err
	}
	if err := f.canStart(); err != nil {
		return nil, err
	}
	j, err := f.d.Platform.Jobs().Enqueue(ctx, api.NewJob{Kind: RestoreKind, Subject: "server://magpie", MaxAttempts: 1, CreatedBy: c.Principal,
		Params: api.Values{"name": name, "by": c.Principal}})
	if err != nil {
		return nil, err
	}
	return f.mustStruct("JobRef", map[string]any{"id": value.UUID(j.ID), "kind": j.Kind, "subject": j.Subject}), nil
}

// backupNamed finds a backup in the server's folder by name, which names
// a file there, never a path.
func (f *serverFacet) backupNamed(name string) (backups.Info, error) {
	list, err := backups.List(f.srv().BackupsDir)
	if err != nil {
		return backups.Info{}, err
	}
	for _, b := range list {
		if b.Name == name {
			return b, nil
		}
	}
	return backups.Info{}, fail(status.NotFound, "there is no backup %q in %s", name, f.srv().BackupsDir)
}

// backupToken is the byte token a backup's bytes go out and come in on.
const backupToken = 1

// downloadBackup streams a backup from the server's backups folder: its
// record first, then its bytes.
func (f *serverFacet) downloadBackup(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := f.input(call, "DownloadBackupInput")
	if err != nil {
		return nil, err
	}
	name := sval.String(in, "name")
	if name == "" {
		return nil, invalid("a download names a backup")
	}
	b, err := f.backupNamed(name)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(backups.Path(f.srv().BackupsDir, b.Name))
	if err != nil {
		return nil, fail(status.Unavailable, "cannot read the backup %q: %v", b.Name, err)
	}
	defer file.Close()
	out := f.mustStruct("BackupData", map[string]any{"backup": f.backupOut(b), "data": value.Token(backupToken)})
	if err := call.Respond(ctx, out); err != nil {
		return nil, err
	}
	w := call.Writer(ctx, backupToken)
	if _, err := io.Copy(w, file); err != nil {
		return nil, err
	}
	return nil, w.Close()
}

// uploadBackup keeps a backup from a byte stream: it writes <name>.part and
// renames it only when every byte arrived.
func (f *serverFacet) uploadBackup(ctx context.Context, call *session.ServerCall, c caller) (any, error) {
	if err := needAdmin(c); err != nil {
		return nil, err
	}
	in, err := f.input(call, "BackupPut")
	if err != nil {
		return nil, err
	}
	name := sval.String(in, "name")
	size := sval.Uint(in, "size")
	if !backups.Valid(name) {
		return nil, invalid("a backup's name is magpie-backup-<UTC time>.tar.gz, with no path")
	}
	dir := f.srv().BackupsDir
	if dir == "" {
		return nil, fail(status.Unavailable, "the server has no backups folder")
	}
	if _, err := os.Stat(backups.Path(dir, name)); err == nil {
		return nil, fail(status.AlreadyExists, "the backup %q is there already", name)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	tok, ok := in["data"].(value.Token)
	if !ok {
		return nil, invalid("a backup's data is a byte stream")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fail(status.Unavailable, "cannot make the backups folder: %v", err)
	}
	part := backups.Path(dir, name+".part")
	file, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fail(status.Unavailable, "cannot write the backup: %v", err)
	}
	n, err := io.Copy(file, readerCtx{ctx, call.Reader(uint64(tok))})
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(part)
		return nil, err
	}
	if uint64(n) != size {
		_ = os.Remove(part)
		return nil, invalid("the backup is %d bytes, not the %d it said", n, size)
	}
	if err := os.Rename(part, backups.Path(dir, name)); err != nil {
		_ = os.Remove(part)
		return nil, err
	}
	fi, err := os.Stat(backups.Path(dir, name))
	if err != nil {
		return nil, err
	}
	return f.backupOut(backups.Info{Name: name, Size: fi.Size(), CreatedAt: fi.ModTime().UTC()}), nil
}

// restoreJob asks the unit to restore the backup and follows it until the
// server restarts.
func (f *serverFacet) restoreJob(ctx context.Context, run api.JobRun) (api.Value, error) {
	job := run.Job()
	name, _ := job.Params["name"].(string)
	by, _ := job.Params["by"].(string)
	if err := f.canStart(); err != nil {
		return nil, err
	}
	ch := f.srv().Upgrade
	id := upgrade.NewID()
	if err := ch.Ask(upgrade.Request{ID: id, Action: upgrade.ActionRestore, Backup: name, Job: hex.EncodeToString(job.ID[:]), By: by}); err != nil {
		return nil, fail(status.FailedPrecondition, "%v", err)
	}
	logf := func(level, text string) { _ = run.Log(ctx, api.LogLine{Level: level, Text: text}) }
	logf("info", "asked the unit to restore "+name)
	st, err := f.follow(ctx, ch, id, logf)
	if err != nil {
		return nil, err
	}
	return api.Values{"state": st.State}, nil
}

// WatchReleases reads the release source every CheckEvery, and upgrades
// the server when an administrator turned that on and the newest release
// has no blockers.
func WatchReleases(ctx context.Context, d Deps) {
	if d.Server == nil {
		return
	}
	f := &serverFacet{newBase(d, interfaces.Server, "magpie.server")}
	st := d.Platform.Storage()
	for {
		var wait time.Duration
		if c, err := release.LastCheck(ctx, st); err == nil && !c.Checked.IsZero() {
			wait = max(0, CheckEvery-time.Since(c.Checked))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		cctx, cancel := context.WithTimeout(ctx, 2*release.RequestTimeout)
		c, err := release.Look(cctx, st, d.Server.Source, time.Now())
		cancel()
		switch {
		case err != nil:
			d.Log.Warn("cannot record the release check", "err", err)
		case c.Problem != "":
			d.Log.Info("the release source did not answer", "source", d.Server.Source.Name(), "err", c.Problem)
		default:
			f.autoUpgrade(ctx, c)
		}
	}
}

func (f *serverFacet) autoUpgrade(ctx context.Context, c release.Check) {
	if !c.Newer(f.srv().Version) || f.canStart() != nil {
		return
	}
	if on, err := release.AutoUpgrade(ctx, f.d.Platform.Storage()); err != nil || !on {
		return
	}
	// One that failed or rolled back to this release is not tried again.
	if s, err := f.srv().Upgrade.State(); err == nil && s != nil && s.Ended() && s.State != upgrade.Done && strings.TrimPrefix(s.To, "v") == strings.TrimPrefix(c.Latest, "v") {
		return
	}
	if bs := f.blockers(ctx, c.Latest, c); len(bs) > 0 {
		f.d.Log.Warn("not upgrading by itself: the newest release has blockers", "to", c.Latest, "blocker", bs[0])
		return
	}
	if _, err := f.enqueue(ctx, "system", c.Latest); err != nil {
		f.d.Log.Warn("cannot start the upgrade", "err", err)
		return
	}
	f.d.Log.Info(fmt.Sprintf("upgrading the server to %s, as an administrator turned that on", c.Latest))
}

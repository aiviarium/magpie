// Package apply is the root-side upgrader: it runs one upgrade that
// magpie serve asked for through package upgrade's channel.
package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/install"
	"github.com/aiviarium/magpie/release"
	"github.com/aiviarium/magpie/upgrade"
)

// Options configure Apply.
type Options struct {
	Layout upgrade.Layout
	Source release.Source
	System install.System
	// Version is the version the server runs now.
	Version string
	Request upgrade.Request
	// Log is told each line as it is written to the upgrade's log.
	Log      func(level, text string)
	OS, Arch string
	// Healthy reports whether the server runs version and is linked
	// (default: the units are active and the local socket says so).
	Healthy                    func(ctx context.Context, version string) error
	HealthTimeout, HealthEvery time.Duration
	// Refresh brings the units and Bun in step with the new program
	// (default: run `magpie server refresh` with it).
	Refresh func(ctx context.Context) error
	// Database dumps and restores the database Magpie runs in Docker;
	// nil when it runs elsewhere, so a rollback cannot restore it.
	Database *Database
}

// Database is the Postgres container an upgrade dumps before it switches
// and restores on a rollback.
type Database struct {
	Container, Name string
}

// ManagedDatabase is the database of server.json when the install runs
// it in Docker: its URL is the install's own secret file.
func ManagedDatabase(serverFile string) *Database {
	c, err := config.ReadServer(serverFile)
	if err != nil || c.Database.URLFile != filepath.Join(c.DataDir, "secrets", install.DatabaseURLFile) {
		return nil
	}
	return &Database{Container: install.PostgresName, Name: install.DatabaseName}
}

// DefaultHealthTimeout is how long a new program has to come up.
const DefaultHealthTimeout = 3 * time.Minute

// unitFiles are the units an upgrade keeps and puts back.
var unitFiles = []string{install.HubUnit, install.ServeUnit, upgrade.UpgradeUnit, upgrade.UpgradePath}

// dumpFile is the database's dump.
func dumpFile(l upgrade.Layout) string { return filepath.Join(l.BeforeDir(), "magpie.dump") }

type run struct {
	o    Options
	st   upgrade.State
	logf *os.File
	mu   sync.Mutex
	// dumped says the database was dumped, so a rollback restores it.
	dumped bool
}

func (r *run) log(level, format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if r.o.Log != nil {
		r.o.Log(level, text)
	}
	if r.logf != nil {
		b, _ := json.Marshal(upgrade.Line{At: time.Now().UTC(), Level: level, Text: text})
		r.mu.Lock()
		_, _ = r.logf.Write(append(b, '\n'))
		r.mu.Unlock()
	}
}

func (r *run) set(state, message string) {
	r.st.State, r.st.Message, r.st.At = state, message, time.Now().UTC().Truncate(time.Millisecond)
	b, _ := json.MarshalIndent(r.st, "", "  ")
	if r.o.Layout.Dir == "" {
		return
	}
	if err := writeFile(r.o.Layout.StateFile(), append(b, '\n'), 0o644); err != nil {
		r.log("error", "cannot record the state %s: %v", state, err)
	}
}

func (r *run) fail(state, format string, args ...any) upgrade.State {
	msg := fmt.Sprintf(format, args...)
	r.log("error", "%s", msg)
	r.set(state, msg)
	return r.st
}

// Apply runs one upgrade to its end: it fetches and checks the release,
// keeps the program, server.json, the units and a dump of the database,
// switches, and rolls back when the new program does not come up healthy.
// Its error is only for a state it cannot record; how the upgrade went
// is the State.
func Apply(ctx context.Context, o Options) (upgrade.State, error) {
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.Arch == "" {
		o.Arch = runtime.GOARCH
	}
	if o.HealthTimeout == 0 {
		o.HealthTimeout = DefaultHealthTimeout
	}
	if o.HealthEvery == 0 {
		o.HealthEvery = 2 * time.Second
	}
	if o.System == nil {
		o.System = install.Exec{}
	}
	if o.Request.ID == "" {
		o.Request.ID = upgrade.NewID()
	}
	r := &run{o: o, st: upgrade.State{ID: o.Request.ID, From: o.Version, To: o.Request.Version, Job: o.Request.Job}}
	if l := o.Layout; l.Dir != "" {
		if err := os.MkdirAll(l.Dir, 0o755); err != nil {
			return r.st, err
		}
		f, err := os.OpenFile(l.LogFile(), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return r.st, err
		}
		defer f.Close()
		r.logf = f
	}
	r.set(upgrade.Running, "")
	tag, err := r.resolve(ctx)
	if err != nil {
		return r.fail(upgrade.Failed, "%v", err), nil
	}
	r.st.To = strings.TrimPrefix(tag, "v")
	r.set(upgrade.Running, "")
	if r.st.To == r.st.From || o.Request.Version == "" && release.ValidTag(r.st.From) && !release.Newer(tag, r.st.From) {
		r.log("info", "the server runs %s, and the newest release is %s", r.st.From, r.st.To)
		r.set(upgrade.Done, "the server runs "+r.st.From+", and the newest release is "+r.st.To)
		return r.st, nil
	}
	r.log("info", "upgrading magpie from %s to %s, from %s", r.st.From, r.st.To, o.Source.Name())
	next, err := r.fetch(ctx, tag)
	if err != nil {
		return r.fail(upgrade.Failed, "%v; nothing was changed", err), nil
	}
	defer os.Remove(next)
	if err := r.keepBefore(ctx); err != nil {
		return r.fail(upgrade.Failed, "keeping what is replaced: %v; nothing was changed", err), nil
	}
	return r.switchTo(ctx, next), nil
}

func (r *run) resolve(ctx context.Context) (string, error) {
	if v := r.o.Request.Version; v != "" {
		if !upgrade.ValidVersion(v) {
			return "", fmt.Errorf("%q is not a release's version, such as 0.2.1", v)
		}
		return "v" + strings.TrimPrefix(v, "v"), nil
	}
	tag, _, err := r.o.Source.Latest(ctx)
	if err != nil {
		return "", fmt.Errorf("the newest release: %w", err)
	}
	return tag, nil
}

func (r *run) assetName() string { return "magpie-" + r.o.OS + "-" + r.o.Arch }

// fetch downloads the release's program for this system next to the
// binary, checked against the release's SHA256SUMS and its signature,
// and checks that it runs here as the release's version.
func (r *run) fetch(ctx context.Context, tag string) (string, error) {
	src := r.o.Source
	src.Warn = func(msg string) { r.log("warn", "%s", msg) }
	sums, err := src.Sums(ctx, tag)
	if err != nil {
		return "", err
	}
	name := r.assetName()
	sum, ok := sums[name]
	if !ok {
		return "", fmt.Errorf("the release %s has no program for %s/%s (%s)", tag, r.o.OS, r.o.Arch, name)
	}
	r.log("info", "fetching %s of %s", name, tag)
	tmp, err := src.Download(ctx, tag, name, filepath.Dir(r.o.Layout.Binary), sum)
	if err != nil {
		return "", err
	}
	r.log("info", "%s matches the release's SHA256SUMS", name)
	out, err := r.o.System.Run(ctx, nil, tmp, "version")
	if err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("the program of %s does not run here: %w", tag, err)
	}
	got := strings.TrimPrefix(strings.TrimSpace(string(out)), "magpie ")
	if want := strings.TrimPrefix(tag, "v"); strings.TrimPrefix(got, "v") != want {
		os.Remove(tmp)
		return "", fmt.Errorf("the program of %s says it is %q", tag, got)
	}
	r.log("info", "it runs here as %s", got)
	return tmp, nil
}

// keepBefore keeps the program, server.json, the units and a dump of the
// database, so a rollback can put them back.
func (r *run) keepBefore(ctx context.Context) error {
	l := r.o.Layout
	dir := l.BeforeDir()
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := copyFile(l.Binary, l.Previous, 0o755); err != nil {
		return fmt.Errorf("the program %s: %w", l.Binary, err)
	}
	if err := copyFile(l.ServerFile, filepath.Join(dir, filepath.Base(l.ServerFile)), 0o644); err != nil {
		return fmt.Errorf("%s: %w", l.ServerFile, err)
	}
	for _, u := range unitFiles {
		if err := copyFile(filepath.Join(l.UnitDir, u), filepath.Join(dir, u), 0o644); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("the unit %s: %w", u, err)
		}
	}
	if db := r.o.Database; db != nil {
		const inside = "/tmp/magpie-before.dump"
		if _, err := r.o.System.Run(ctx, nil, "docker", "exec", db.Container, "pg_dump", "-U", db.Name, "-Fc", "-f", inside, db.Name); err != nil {
			return fmt.Errorf("dumping the database: %w", err)
		}
		if _, err := r.o.System.Run(ctx, nil, "docker", "cp", db.Container+":"+inside, dumpFile(l)); err != nil {
			return fmt.Errorf("copying the database's dump out: %w", err)
		}
		r.dumped = true
		r.log("info", "dumped the database into %s", dumpFile(l))
	} else {
		r.log("warn", "the database is not one Magpie runs, so a rollback cannot restore it; back it up yourself")
	}
	r.log("info", "kept the program as %s, and server.json and the units in %s", l.Previous, dir)
	return nil
}

// restoreDatabase puts the dump back, with magpie serve stopped.
func (r *run) restoreDatabase(ctx context.Context) error {
	db := r.o.Database
	if db == nil || !r.dumped {
		return nil
	}
	if err := r.systemctl(ctx, "stop", install.ServeUnit); err != nil {
		return fmt.Errorf("stopping %s: %w", install.ServeUnit, err)
	}
	const inside = "/tmp/magpie-before.dump"
	if _, err := r.o.System.Run(ctx, nil, "docker", "cp", dumpFile(r.o.Layout), db.Container+":"+inside); err != nil {
		return fmt.Errorf("copying the dump in: %w", err)
	}
	if _, err := r.o.System.Run(ctx, nil, "docker", "exec", db.Container, "pg_restore", "-U", db.Name, "-d", db.Name, "--clean", "--if-exists",
		"--single-transaction", inside); err != nil {
		return fmt.Errorf("restoring the database: %w", err)
	}
	r.log("info", "put the database back as it was before the upgrade")
	return nil
}

func (r *run) switchTo(ctx context.Context, next string) upgrade.State {
	l := r.o.Layout
	if err := os.Rename(next, l.Binary); err != nil {
		return r.fail(upgrade.Failed, "replacing %s: %v; nothing was changed", l.Binary, err)
	}
	r.log("info", "%s is the new program", l.Binary)
	r.set(upgrade.Restarting, "")
	cause := ""
	if err := r.refreshAndRestart(ctx); err != nil {
		cause = err.Error()
	} else if err := r.waitHealthy(ctx, r.st.To); err != nil {
		cause = err.Error()
	}
	if cause == "" {
		r.log("info", "the server runs %s", r.st.To)
		r.set(upgrade.Done, "the server runs "+r.st.To)
		return r.st
	}
	r.log("error", "the new program did not come up healthy: %s", cause)
	r.log("info", "rolling back to %s", r.st.From)
	if err := r.rollback(ctx); err != nil {
		return r.fail(upgrade.Failed, "%s; and the rollback failed: %v. The program before is %s, and server.json, the units and the database's dump are in %s: put them back by hand and restart %s",
			cause, err, l.Previous, l.BeforeDir(), strings.Join(r.units(), " and "))
	}
	return r.fail(upgrade.RolledBack, "%s; the server runs %s again", cause, r.st.From)
}

func (r *run) systemctl(ctx context.Context, args ...string) error {
	_, err := r.o.System.Run(ctx, nil, "systemctl", args...)
	return err
}

// units are the units that run the server: magpie serve, and the hub of
// --own-hub when it is installed.
func (r *run) units() []string {
	units := []string{install.ServeUnit}
	if _, err := os.Stat(filepath.Join(r.o.Layout.UnitDir, install.HubUnit)); err == nil {
		units = append([]string{install.HubUnit}, units...)
	}
	return units
}

func (r *run) refreshAndRestart(ctx context.Context) error {
	if r.o.Refresh != nil {
		if err := r.o.Refresh(ctx); err != nil {
			return fmt.Errorf("bringing the units and Bun in step with the new program: %w", err)
		}
	} else if _, err := r.o.System.Run(ctx, nil, r.o.Layout.Binary, "server", "refresh"); err != nil {
		return fmt.Errorf("bringing the units and Bun in step with the new program: %w", err)
	}
	return r.restart(ctx)
}

func (r *run) restart(ctx context.Context) error {
	r.log("info", "restarting %s", strings.Join(r.units(), ", "))
	for _, u := range r.units() {
		if err := r.systemctl(ctx, "restart", u); err != nil {
			return fmt.Errorf("restarting %s: %w", u, err)
		}
	}
	return nil
}

func (r *run) waitHealthy(ctx context.Context, version string) error {
	ctx, cancel := context.WithTimeout(ctx, r.o.HealthTimeout)
	defer cancel()
	healthy := r.o.Healthy
	if healthy == nil {
		healthy = r.defaultHealthy
	}
	var last error
	for {
		if last = healthy(ctx, version); last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the server did not run %s and link to the hub within %v: %v", version, r.o.HealthTimeout, last)
		case <-time.After(r.o.HealthEvery):
		}
	}
}

func (r *run) defaultHealthy(ctx context.Context, version string) error {
	for _, u := range r.units() {
		if out, err := r.o.System.Run(ctx, nil, "systemctl", "is-active", u); err != nil || strings.TrimSpace(string(out)) != "active" {
			return fmt.Errorf("%s is not active", u)
		}
	}
	st, err := install.Fetch(ctx, r.o.Layout.Socket)
	if err != nil {
		return err
	}
	switch {
	case strings.TrimPrefix(st.Version, "v") != version:
		return fmt.Errorf("magpie serve runs %s", st.Version)
	case !st.Linked:
		return errors.New("magpie serve is not linked to the hub yet")
	}
	return nil
}

// rollback puts back the program, server.json, the units and the
// database, and waits for the server to run the version before.
func (r *run) rollback(ctx context.Context) error {
	l := r.o.Layout
	if err := copyFile(l.Previous, l.Binary+".rollback", 0o755); err != nil {
		return err
	}
	if err := os.Rename(l.Binary+".rollback", l.Binary); err != nil {
		return err
	}
	dir := l.BeforeDir()
	if err := copyFile(filepath.Join(dir, filepath.Base(l.ServerFile)), l.ServerFile, 0o644); err != nil {
		return err
	}
	for _, u := range unitFiles {
		src := filepath.Join(dir, u)
		if _, err := os.Stat(src); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				_ = os.Remove(filepath.Join(l.UnitDir, u))
				continue
			}
			return err
		}
		if err := copyFile(src, filepath.Join(l.UnitDir, u), 0o644); err != nil {
			return err
		}
	}
	if err := r.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err := r.restoreDatabase(ctx); err != nil {
		return err
	}
	if err := r.restart(ctx); err != nil {
		return err
	}
	return r.waitHealthy(ctx, r.st.From)
}

func copyFile(from, to string, mode os.FileMode) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := to + ".tmp"
	dst, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		os.Remove(tmp)
		return err
	}
	if err := dst.Chmod(mode); err != nil {
		dst.Close()
		os.Remove(tmp)
		return err
	}
	if err := dst.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, to)
}

func writeFile(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

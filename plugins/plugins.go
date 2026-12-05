package plugins

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/exthost"
	"github.com/aiviarium/rookery/platform/jobs"
)

// Installing is a plugin a part installs into.
type Installing struct {
	Plugin     string
	Manifest   *plugindef.Manifest
	Definition *plugindef.Definition
	Dir        string
	// From is the version installed before, "" on a first install.
	From string
	// MigrateData runs plugin.ts's migrateData in the extension host; it
	// is nil unless this is an upgrade and the definition exports it.
	MigrateData func(ctx context.Context) error
}

// Part is a piece of the platform a plugin installs into: its data
// (data.Data), its raw SQL (rawsql.SQL) and its webhooks. Runtime adapts
// each to this.
type Part interface {
	Install(ctx context.Context, p Installing) error
	Uninstall(ctx context.Context, plugin string, purge bool) error
}

// Options configure a Manager.
type Options struct {
	Host     *exthost.Host
	Platform api.Facilities
	Store    Store
	// Parts are installed into in order, and uninstalled from in reverse.
	Parts []Part
	// Signer signs client halves; nil serves none.
	Signer *Signer
	// WebKeys puts the plugins' certificates in the hub document's
	// ref.web. Set it only for a hub with the Web Profile on (hubserver
	// with OIDC): any other refuses ref.web.
	WebKeys bool
	// ModulesDir is where client halves' files go for the hub's web
	// server (hubserver's modules directory).
	ModulesDir string
	// Bun builds a client half that is TypeScript into a single-file
	// module; "" takes only client halves that are .js already.
	Bun string
	// Sandbox evaluates definitions, for InstallDir.
	Sandbox Sandbox
	// Caller says who a call that came through the hub acts for.
	Caller func(ctx context.Context, call *session.ServerCall) api.Actor
	// Now is the clock; time.Now by default.
	Now func() time.Time
	// RestartWindow bounds the sliding window within which host-half
	// exits count toward the restart limit; DefaultRestartWindow by default.
	RestartWindow time.Duration
	Log           *slog.Logger
}

// DefaultRestartWindow is how long recent plugin crashes stay counted
// toward the five-restart limit.
const DefaultRestartWindow = 10 * time.Minute

type timer interface {
	Stop() bool
}

// Manager runs the installed plugins.
type Manager struct {
	o         Options
	log       *slog.Logger
	now       func() time.Time
	window    time.Duration
	afterFunc func(time.Duration, func()) timer

	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	closed   bool
	active   map[string]*running // by plugin id
	facets   map[string]*published
	modules  map[string]*Module         // signed client halves, by plugin id
	kinds    map[string]map[string]bool // the job kinds each plugin handles, by plugin id
	session  *session.Session           // the host session the plugins were activated on
	changed  chan struct{}
	restarts map[string][]time.Time
	timers   map[string]timer

	refreshing sync.Mutex // one refresh at a time
}

type running struct {
	rec      Record
	manifest *plugindef.Manifest
	revoke   func()
	facets   []string
}

type published struct {
	key   string // the host's definition, canonically encoded
	facet *node.Facet
}

// New makes a manager; Run starts it and Close stops its restart timers.
func New(o Options) *Manager {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	win := o.RestartWindow
	if win <= 0 {
		win = DefaultRestartWindow
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		o:         o,
		log:       o.Log,
		now:       now,
		window:    win,
		afterFunc: func(d time.Duration, fn func()) timer { return time.AfterFunc(d, fn) },
		ctx:       ctx,
		cancel:    cancel,
		active:    map[string]*running{},
		facets:    map[string]*published{},
		modules:   map[string]*Module{},
		kinds:     map[string]map[string]bool{},
		changed:   make(chan struct{}),
		restarts:  map[string][]time.Time{},
		timers:    map[string]timer{},
	}
}

// Close cancels pending restarts and stops the manager's restart timers.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.stopTimersLocked()
	cancel := m.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) stopTimerLocked(plugin string) {
	if t := m.timers[plugin]; t != nil {
		t.Stop()
		delete(m.timers, plugin)
	}
}

func (m *Manager) stopTimersLocked() {
	for id, t := range m.timers {
		if t != nil {
			t.Stop()
		}
		delete(m.timers, id)
	}
}

// Changed is closed when the facets or ref.web change.
func (m *Manager) Changed() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.changed
}

func (m *Manager) signal() {
	m.mu.Lock()
	close(m.changed)
	m.changed = make(chan struct{})
	m.mu.Unlock()
}

// Install is a plugin to install, as reviewed: its folder, where it came
// from, and its manifest and definition.
type Install struct {
	Dir, Source, Commit string
	Manifest            *plugindef.Manifest
	Definition          *plugindef.Definition
}

// InstallDir evaluates the plugin in dir in the sandbox and installs it.
func (m *Manager) InstallDir(ctx context.Context, dir, source, commit string) (Record, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return Record{}, err
	}
	man, def, err := m.o.Sandbox.Read(ctx, dir)
	if err != nil {
		return Record{}, err
	}
	return m.Install(ctx, Install{Dir: dir, Source: source, Commit: commit, Manifest: man, Definition: def})
}

// Install installs a plugin or updates it, and starts it: its parts, its
// client half, and its record with the definition it was accepted with.
func (m *Manager) Install(ctx context.Context, in Install) (Record, error) {
	man, dir := in.Manifest, in.Dir
	if err := man.CheckRookery(); err != nil {
		return Record{}, err
	}
	var mod *Module
	if man.Entry.Client != "" {
		var err error
		mod, err = m.buildClient(ctx, man, dir)
		if err != nil {
			return Record{}, fmt.Errorf("plugin %s: the client half: %w", man.ID, err)
		}
	}
	inst := Installing{Plugin: man.ID, Manifest: man, Definition: in.Definition, Dir: dir}
	old, oldErr := m.o.Store.Get(ctx, man.ID)
	if oldErr == nil {
		inst.From = old.Version
	}
	if in.Definition.MigratesData && inst.From != "" && inst.From != man.Version {
		inst.MigrateData = func(ctx context.Context) error {
			return m.migrateData(ctx, man, dir, inst.From)
		}
	}
	for _, p := range m.o.Parts {
		if err := p.Install(ctx, inst); err != nil {
			return Record{}, fmt.Errorf("plugin %s: %w", man.ID, err)
		}
	}
	rec := Record{ID: man.ID, Dir: dir, Source: in.Source, Commit: in.Commit, Version: man.Version, Manifest: man.Raw,
		Definition: in.Definition.Encoded, Enabled: true}
	if oldErr == nil {
		rec.Enabled = old.Enabled
	}
	var docs [][]byte
	if oldErr == nil {
		if _, oldDef, err := old.Decode(); err == nil {
			for _, d := range oldDef.Interfaces {
				docs = append(docs, d.Document)
			}
		}
	}
	for _, d := range in.Definition.Interfaces {
		docs = append(docs, d.Document)
	}
	if err := m.o.Store.Save(ctx, rec, docs); err != nil {
		return Record{}, err
	}
	m.mu.Lock()
	if mod != nil {
		m.modules[man.ID] = mod
	} else {
		delete(m.modules, man.ID)
	}
	delete(m.restarts, man.ID)
	m.stopTimerLocked(man.ID)
	m.mu.Unlock()
	// Run activates every enabled plugin on a new host session; once it
	// took this one, a plugin installed now starts here.
	if m.o.Host != nil {
		if s := m.o.Host.Current(); s != nil && rec.Enabled && m.onSession(s) {
			m.deactivate(ctx, s, man.ID)
			m.activate(ctx, s, rec)
		}
	}
	m.signal()
	return m.o.Store.Get(ctx, man.ID)
}

// Uninstall stops a plugin and removes it; purge also drops its data.
func (m *Manager) Uninstall(ctx context.Context, id string, purge bool) error {
	if _, err := m.o.Store.Get(ctx, id); err != nil {
		return err
	}
	if m.o.Host != nil {
		if s := m.o.Host.Current(); s != nil {
			m.deactivate(ctx, s, id)
		}
	}
	m.unhandleAll(id)
	if m.o.Platform != nil {
		n, err := m.o.Platform.Jobs().FailQueued(ctx, id+".", api.Failure{Code: uint64(status.FailedPrecondition),
			Message: "plugin " + id + " was uninstalled", Reason: "plugin.uninstalled"})
		if err != nil {
			return fmt.Errorf("plugin %s: its waiting jobs: %w", id, err)
		}
		if n > 0 {
			m.log.Info("failed the waiting jobs of an uninstalled plugin", "plugin", id, "jobs", n)
		}
	}
	for i := len(m.o.Parts) - 1; i >= 0; i-- {
		if err := m.o.Parts[i].Uninstall(ctx, id, purge); err != nil {
			return fmt.Errorf("plugin %s: %w", id, err)
		}
	}
	if err := m.o.Store.Delete(ctx, id); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.modules, id)
	delete(m.restarts, id)
	m.stopTimerLocked(id)
	m.mu.Unlock()
	m.signal()
	return nil
}

// SetEnabled turns a plugin on or off.
func (m *Manager) SetEnabled(ctx context.Context, id string, on bool) (Record, error) {
	rec, err := m.o.Store.Get(ctx, id)
	if err != nil {
		return Record{}, err
	}
	rec.Enabled = on
	if on {
		rec.Problem = ""
	}
	if err := m.o.Store.Put(ctx, rec); err != nil {
		return Record{}, err
	}
	m.mu.Lock()
	m.stopTimerLocked(id)
	if on {
		delete(m.restarts, id)
	}
	m.mu.Unlock()
	if m.o.Host != nil {
		if s := m.o.Host.Current(); s != nil {
			if on {
				m.activate(ctx, s, rec)
			} else {
				m.deactivate(ctx, s, id)
			}
		}
	}
	m.signal()
	return m.o.Store.Get(ctx, id)
}

func (m *Manager) onSession(s *session.Session) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.session == s
}

// Active is the ids of the plugins running now.
func (m *Manager) Active() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.active))
	for id := range m.active {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// permissions are those a running plugin's manifest asks for.
func (m *Manager) permissions(id string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.active[id]; r != nil {
		return r.manifest.Permissions
	}
	return nil
}

// FacetsOf is the facets a running plugin's host half publishes.
func (m *Manager) FacetsOf(id string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.active[id]; r != nil {
		return append([]string(nil), r.facets...)
	}
	return nil
}

// Run activates the enabled plugins on each host session, and keeps
// the published facets in step with what the host publishes. Run it on
// the leader, beside the Host's own Run.
func (m *Manager) Run(ctx context.Context) error {
	stopOnCancel := context.AfterFunc(ctx, m.Close)
	defer stopOnCancel()
	defer m.Close()
	recs, err := m.o.Store.List(ctx)
	if err != nil {
		return err
	}
	for _, r := range recs {
		man, err := plugindef.ParseManifest(r.Manifest)
		if err != nil {
			m.log.Warn("an installed plugin's manifest no longer reads", "plugin", r.ID, "err", err)
			continue
		}
		if man.Entry.Client != "" {
			if mod, err := m.buildClient(ctx, man, r.Dir); err == nil {
				m.mu.Lock()
				m.modules[man.ID] = mod
				m.mu.Unlock()
			} else {
				m.log.Warn("cannot build a plugin's client half", "plugin", r.ID, "err", err)
			}
		}
	}
	for {
		changed := m.o.Host.Changed()
		s := m.o.Host.Current()
		m.mu.Lock()
		other := s != m.session
		var stale []string
		if other {
			m.session = s
			m.active = map[string]*running{}
			m.stopTimersLocked()
			for p := range m.kinds {
				stale = append(stale, p)
			}
		}
		m.mu.Unlock()
		if other {
			// The plugins of the session that ended run nothing now; their
			// jobs wait until they register their kinds again.
			for _, p := range stale {
				m.unhandleAll(p)
			}
			if s != nil {
				m.activateAll(ctx, s)
			}
		}
		m.refresh(s)
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
}

func (m *Manager) activateAll(ctx context.Context, s *session.Session) {
	recs, err := m.o.Store.List(ctx)
	if err != nil {
		m.log.Error("cannot list the plugins", "err", err)
		return
	}
	for _, r := range recs {
		if r.Enabled {
			m.activate(ctx, s, r)
		}
	}
}

// activate starts a plugin's host half on s.
func (m *Manager) activate(ctx context.Context, s *session.Session, rec Record) {
	man, err := plugindef.ParseManifest(rec.Manifest)
	if err != nil {
		m.fail(ctx, rec.ID, err)
		return
	}
	r := &running{rec: rec, manifest: man}
	if man.Entry.Server != "" {
		token, revoke := m.o.Host.Tokens().Issue(exthost.Grant{Plugin: rec.ID, Permissions: man.Permissions})
		facets, err := m.callActivate(ctx, s, rec, token)
		if err != nil {
			revoke()
			m.unhandleAll(rec.ID)
			m.fail(ctx, rec.ID, err)
			return
		}
		r.revoke, r.facets = revoke, facets
	}
	m.mu.Lock()
	m.active[rec.ID] = r
	m.mu.Unlock()
	if rec.Problem != "" {
		_ = m.o.Store.SetProblem(ctx, rec.ID, "")
	}
	m.log.Info("plugin started", "plugin", rec.ID, "facets", r.facets)
	// The host published its facets before it answered: publish them now.
	m.refresh(s)
}

func (m *Manager) fail(ctx context.Context, id string, err error) {
	m.log.Warn("a plugin could not start", "plugin", id, "err", err)
	_ = m.o.Store.SetProblem(ctx, id, err.Error())
}

func (m *Manager) callActivate(ctx context.Context, s *session.Session, rec Record, token string) ([]string, error) {
	f, err := extFacet(s)
	if err != nil {
		return nil, err
	}
	meth, err := node.MethodByName(f, "activate")
	if err != nil {
		return nil, err
	}
	t := sval.New(f)
	in, err := t.Struct("Activate", map[string]any{"plugin": rec.ID, "dir": rec.Dir, "manifest": string(rec.Manifest), "token": token})
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := s.Unary(cctx, f.ID, meth.ID, in, nil)
	if err != nil {
		return nil, err
	}
	fs, err := t.Fields("Activated", out)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range sval.List(fs, "facets") {
		if s, ok := n.(string); ok {
			names = append(names, s)
		}
	}
	return names, nil
}

func (m *Manager) deactivate(ctx context.Context, s *session.Session, id string) {
	m.mu.Lock()
	r := m.active[id]
	delete(m.active, id)
	m.mu.Unlock()
	if r == nil {
		return
	}
	if r.manifest.Entry.Server != "" {
		if f := s.PeerFacet(exthost.ExtFacet); f != nil {
			if meth, err := node.MethodByName(f, "deactivate"); err == nil {
				cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				_, err := s.Unary(cctx, f.ID, meth.ID, id, nil)
				cancel()
				if err != nil {
					m.log.Warn("the extension host did not stop a plugin cleanly", "plugin", id, "err", err)
				}
			}
		}
	}
	if r.revoke != nil {
		r.revoke()
	}
	m.o.Host.Tokens().RevokePlugin(id)
	m.unhandleAll(id)
	m.refresh(s)
}

// Exited is told when a plugin's worker ended by itself: it starts the
// plugin again after a wait, up to five times within RestartWindow.
func (m *Manager) Exited(plugin, message string) {
	now := m.now()
	cutoff := now.Add(-m.window)
	m.mu.Lock()
	r := m.active[plugin]
	delete(m.active, plugin)
	if m.closed {
		m.mu.Unlock()
		m.unhandleAll(plugin)
		m.signal()
		return
	}
	recent := m.restarts[plugin][:0]
	for _, ts := range m.restarts[plugin] {
		if ts.After(cutoff) {
			recent = append(recent, ts)
		}
	}
	recent = append(recent, now)
	m.restarts[plugin] = recent
	n := len(recent)
	s := m.session
	rctx := m.ctx
	m.stopTimerLocked(plugin)
	if r == nil || s == nil {
		m.mu.Unlock()
		m.unhandleAll(plugin)
		m.signal()
		return
	}
	if n > 5 {
		m.mu.Unlock()
		m.unhandleAll(plugin)
		m.signal()
		m.fail(rctx, plugin, fmt.Errorf("its host half ended %d times in %s: %s", n-1, m.window, message))
		return
	}
	var t timer
	t = m.afterFunc(time.Duration(n)*time.Second, func() {
		m.mu.Lock()
		if m.closed || rctx.Err() != nil || m.timers[plugin] != t || (m.o.Host != nil && m.o.Host.Current() != s) {
			if m.timers[plugin] == t {
				delete(m.timers, plugin)
			}
			m.mu.Unlock()
			return
		}
		delete(m.timers, plugin)
		m.mu.Unlock()
		rec, err := m.o.Store.Get(rctx, plugin)
		if err != nil || !rec.Enabled || rctx.Err() != nil {
			return
		}
		m.activate(rctx, s, rec)
		m.signal()
	})
	m.timers[plugin] = t
	m.mu.Unlock()
	m.unhandleAll(plugin)
	m.signal()
}

// migrateData runs plugin.ts's migrateData in the extension host, with
// a token that may alter the plugin's collections (ExtHost.alter).
func (m *Manager) migrateData(ctx context.Context, man *plugindef.Manifest, dir, from string) error {
	wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	s, err := m.o.Host.Session(wctx)
	cancel()
	if err != nil {
		return err
	}
	f, err := extFacet(s)
	if err != nil {
		return err
	}
	meth, err := node.MethodByName(f, "migrateData")
	if err != nil {
		return err
	}
	token, revoke := m.o.Host.Tokens().Issue(exthost.Grant{Plugin: man.ID, Permissions: man.Permissions, Migrating: true})
	defer revoke()
	t := sval.New(f)
	in, err := t.Struct("MigrateData", map[string]any{"plugin": man.ID, "dir": dir, "entry": man.Entry.Definition, "from": from, "token": token})
	if err != nil {
		return err
	}
	mctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if _, err = s.Unary(mctx, f.ID, meth.ID, in, nil); err != nil {
		return fmt.Errorf("migrateData from %s: %w", from, err)
	}
	return nil
}

// Handle registers a job kind a plugin's server half runs
// (ExtHost.handle): from now until the plugin stops, the platform's jobs
// of the kind run in its host half. ExtHost.handle checks the permission
// jobs.
func (m *Manager) Handle(plugin string, k exthost.JobKind) error {
	if m.o.Platform == nil {
		return fmt.Errorf("no platform to run jobs on: %w", api.ErrPrecondition)
	}
	if err := jobs.CheckKind(k.Kind); err != nil {
		return err
	}
	maxAttempts := k.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	timeout := k.Timeout
	if timeout <= 0 {
		timeout = time.Hour
	}
	m.mu.Lock()
	if m.kinds[plugin] == nil {
		m.kinds[plugin] = map[string]bool{}
	}
	m.kinds[plugin][k.Kind] = true
	m.mu.Unlock()
	m.o.Platform.Jobs().Handle(k.Kind, api.JobHandlerFunc(func(ctx context.Context, run api.JobRun) (api.Value, error) {
		ctx, cancel := context.WithTimeout(ctx, min(timeout, 24*time.Hour))
		defer cancel()
		return m.runJob(ctx, plugin, run)
	}), api.HandlerOptions{MaxAttempts: maxAttempts})
	return nil
}

// Unhandle stops running a job kind of a plugin. Its queued jobs wait.
func (m *Manager) Unhandle(plugin, kind string) {
	m.mu.Lock()
	known := m.kinds[plugin][kind]
	delete(m.kinds[plugin], kind)
	m.mu.Unlock()
	if known && m.o.Platform != nil {
		m.o.Platform.Jobs().Unhandle(kind)
	}
}

// unhandleAll stops running every job kind of a plugin.
func (m *Manager) unhandleAll(plugin string) {
	m.mu.Lock()
	ks := m.kinds[plugin]
	delete(m.kinds, plugin)
	m.mu.Unlock()
	if m.o.Platform == nil {
		return
	}
	for k := range ks {
		m.o.Platform.Jobs().Unhandle(k)
	}
}

// HandledKinds are the job kinds a plugin handles now, sorted.
func (m *Manager) HandledKinds(plugin string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.kinds[plugin]))
	for k := range m.kinds[plugin] {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func extFacet(s *session.Session) (*schema.Facet, error) {
	f := s.PeerFacet(exthost.ExtFacet)
	if f == nil {
		return nil, session.Errorf(status.Unavailable, "the extension host publishes no %s", exthost.ExtFacet)
	}
	if err := conform.Implements(f, interfaces.Ext); err != nil {
		return nil, session.Errorf(status.Unavailable, "the extension host's %s: %v", exthost.ExtFacet, err)
	}
	return f, nil
}

// runJob runs one attempt of a plugin's job in its host half.
func (m *Manager) runJob(ctx context.Context, plugin string, run api.JobRun) (api.Value, error) {
	m.mu.Lock()
	_, active := m.active[plugin]
	m.mu.Unlock()
	if !active {
		return nil, api.Fail(uint64(status.Unavailable), "", "plugin "+plugin+" is not running")
	}
	wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	s, err := m.o.Host.Session(wctx)
	cancel()
	if err != nil {
		return nil, err
	}
	f, err := extFacet(s)
	if err != nil {
		return nil, err
	}
	meth, err := node.MethodByName(f, "job")
	if err != nil {
		return nil, err
	}
	j := run.Job()
	token, revoke := m.o.Host.Tokens().Issue(exthost.Grant{Plugin: plugin, Permissions: m.permissions(plugin), Job: run})
	defer revoke()
	t := sval.New(f)
	fields := map[string]any{"plugin": plugin, "kind": j.Kind, "id": value.UUID(j.ID), "attempt": uint64(max(j.Attempt, 1)),
		"maxAttempts": uint64(max(j.MaxAttempts, 1)), "params": sval.ValuesOut(t, j.Params), "token": token}
	if j.Subject != "" {
		fields["subject"] = j.Subject
	}
	in, err := t.Struct("JobCall", fields)
	if err != nil {
		return nil, err
	}
	out, err := s.Unary(ctx, f.ID, meth.ID, in, nil)
	if err != nil {
		return nil, jobFailure(err)
	}
	return sval.ValueIn(t, out)
}

// jobFailure keeps the code of an error the host half answered with.
func jobFailure(err error) error {
	var se *session.Error
	if errors.As(err, &se) {
		return api.Fail(uint64(se.Code), "", se.Message)
	}
	return err
}

// EnqueueWebhook enqueues the job a plugin's webhook names, with the
// delivery as its params, as the plugin.
func (m *Manager) EnqueueWebhook(ctx context.Context, plugin, name string, params api.Values) (api.Job, error) {
	rec, err := m.o.Store.Get(ctx, plugin)
	if err != nil {
		return api.Job{}, err
	}
	_, def, err := rec.Decode()
	if err != nil {
		return api.Job{}, err
	}
	w, ok := def.Webhook(name)
	if !ok {
		return api.Job{}, fmt.Errorf("plugin %s has no webhook %s: %w", plugin, name, api.ErrNotFound)
	}
	if !rec.Enabled {
		return api.Job{}, fmt.Errorf("plugin %s is turned off: %w", plugin, api.ErrPrecondition)
	}
	return m.o.Platform.Jobs().Enqueue(ctx, api.NewJob{Kind: w.Job, Params: params, CreatedBy: "plugin:" + plugin})
}

// buildClient makes a plugin's client half a signed single-file module
// and writes its file where the hub serves it.
func (m *Manager) buildClient(ctx context.Context, man *plugindef.Manifest, dir string) (*Module, error) {
	if m.o.Signer == nil {
		return nil, nil
	}
	entry := filepath.Join(dir, man.Entry.Client)
	var file []byte
	var err error
	switch filepath.Ext(entry) {
	case ".js", ".mjs":
		file, err = os.ReadFile(entry)
	default:
		file, err = bundleClient(ctx, m.o.Bun, entry)
	}
	if err != nil {
		return nil, err
	}
	mod, err := m.o.Signer.Sign(ctx, man.ID, man.Version, file)
	if err != nil {
		return nil, err
	}
	if err := WriteModule(m.o.ModulesDir, mod); err != nil {
		return nil, fmt.Errorf("write the module: %w", err)
	}
	return mod, nil
}

// bundleClient builds a TypeScript client half into one ES module.
func bundleClient(ctx context.Context, bun, entry string) ([]byte, error) {
	if bun == "" {
		return nil, fmt.Errorf("%s is TypeScript and there is no bun to build it: %w", filepath.Base(entry), api.ErrInvalid)
	}
	out, err := os.MkdirTemp("", "rookery-client-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(out)
	bctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(bctx, bun, "build", entry, "--target=browser", "--format=esm", "--minify",
		"--outfile="+filepath.Join(out, "client.js"))
	cmd.Dir = filepath.Dir(entry)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "NO_COLOR=1"}
	if b, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("bun build: %v: %s", err, strings.TrimSpace(string(b)))
	}
	return os.ReadFile(filepath.Join(out, "client.js"))
}

// ModuleOf is a plugin's signed client half, or nil.
func (m *Manager) ModuleOf(id string) *Module {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.modules[id]
}

// WebExtension is the hub document's ref.web: the certificates of the
// plugins whose client halves are served. Nil when there are none.
func (m *Manager) WebExtension(ctx context.Context) ([]byte, error) {
	if m.o.Signer == nil || !m.o.WebKeys {
		return nil, nil
	}
	m.mu.Lock()
	var ids []string
	for id, mod := range m.modules {
		if mod != nil {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	if len(ids) == 0 {
		return nil, nil
	}
	return m.o.Signer.WebExtension(ctx, ids)
}

// Interfaces are the canonical interface documents that enabled plugins
// brought, including historical versions kept across upgrades so hosts
// running an earlier service stay valid until apply updates them.
func (m *Manager) Interfaces(ctx context.Context) ([][]byte, error) {
	recs, err := m.o.Store.List(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].ID < recs[j].ID })
	var out [][]byte
	seen := map[string]bool{}
	add := func(doc []byte) {
		if len(doc) == 0 || seen[string(doc)] {
			return
		}
		seen[string(doc)] = true
		out = append(out, doc)
	}
	for _, r := range recs {
		if !r.Enabled {
			continue
		}
		hist, err := m.o.Store.Interfaces(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		for _, doc := range hist {
			add(doc)
		}
		_, def, err := r.Decode()
		if err != nil {
			m.log.Warn("a plugin's record does not decode; its interfaces are left out", "plugin", r.ID, "err", err)
			continue
		}
		for _, d := range def.Interfaces {
			add(d.Document)
		}
	}
	return out, nil
}

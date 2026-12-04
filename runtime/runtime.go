// Package runtime assembles the extension host and the plugins for
// `rookery serve`: the parts that live outside the facilities (data, raw
// SQL, settings, connections, documents) plug in through Options, and
// rookery/cmd wires the rest (plan section 17: cmd is where the domain
// meets the platform's implementation).
//
// A Runtime runs on the leader only: its host's plugins publish their
// facets on node rookery, which only the leader holds, and their jobs
// run where the platform's jobs run.
package runtime

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/hub"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/exthost"
	"github.com/aiviarium/rookery/platform/plugins"
	"github.com/aiviarium/rookery/platform/seal"
)

// Options configure a Runtime.
type Options struct {
	Platform api.Facilities
	// PlatformFacets builds the platform's facets that plugins call on
	// the extension host's pipe, with the caller that reads the call's
	// token: facets.Build(facets.Deps{..., Caller: caller}).
	PlatformFacets func(caller func(context.Context, *session.ServerCall) api.Actor) ([]*node.Facet, error)
	// ServeFacets are more Go facets on the pipe, for the built-in host
	// halves (the documents' rookery.doctable).
	ServeFacets func() ([]*node.Facet, error)
	// Store keeps the installed plugins and the web keys
	// (plugins.PGStore); nil keeps them in memory.
	Store plugins.Store
	// SealKey seals the web keys. Nil serves no client halves.
	SealKey *seal.Key
	// Parts install what a plugin's definition declares (Parts.Install).
	Parts []plugins.Part
	// Alter changes a plugin's collection during its migrateData
	// (Parts.Alter); nil refuses.
	Alter func(ctx context.Context, plugin string, a exthost.Alter) error
	// Bun runs the extension host and builds client halves; "" finds it
	// (exthost.FindBun).
	Bun string
	// HostCommand runs the host; nil runs the embedded bundle, extracted
	// under StateDir.
	HostCommand func(ctx context.Context) (*exec.Cmd, error)
	StateDir    string
	// ModulesDir is where client halves' files go: the hub's modules
	// directory (hubserver.Config.ModulesDir).
	ModulesDir string
	// WebKeys puts the plugins' certificates in ref.web; only for a hub
	// with the Web Profile on.
	WebKeys bool
	// Builtin are plugin folders installed (or updated) at every start.
	Builtin []string
	// Caller says who a call through the hub acts for (serve's caller).
	Caller func(ctx context.Context, call *session.ServerCall) api.Actor
	Log    *slog.Logger
}

// Runtime is the extension host and the plugins.
type Runtime struct {
	o       Options
	Host    *exthost.Host
	Plugins *plugins.Manager
	Signer  *plugins.Signer
	// Sandbox evaluates plugins' definitions.
	Sandbox plugins.Sandbox
}

// New assembles a runtime. It starts nothing.
func New(ctx context.Context, o Options) (*Runtime, error) {
	if o.Platform == nil {
		return nil, errors.New("runtime: the facilities are required")
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Store == nil {
		o.Store = plugins.NewMemoryStore()
	}
	if o.Bun == "" {
		o.Bun, _ = exthost.FindBun()
	}
	r := &Runtime{o: o}
	cmd := o.HostCommand
	if cmd == nil {
		if o.Bun == "" {
			return nil, errors.New("runtime: bun is not installed, so plugins cannot run")
		}
		dir := o.StateDir
		if dir == "" {
			return nil, errors.New("runtime: a state directory is required for the extension host's bundle")
		}
		cmd = exthost.BundleCommand(o.Bun, filepath.Join(dir, "exthost"))
	}
	var mgr *plugins.Manager
	r.Host = exthost.New(exthost.Options{
		Command:     cmd,
		Facets:      o.PlatformFacets,
		ServeFacets: o.ServeFacets,
		OnExited: func(plugin, message string) {
			if mgr != nil {
				mgr.Exited(plugin, message)
			}
		},
		OnHandle: func(plugin string, k exthost.JobKind) error {
			if mgr == nil {
				return errors.New("the plugins are starting")
			}
			return mgr.Handle(plugin, k)
		},
		OnUnhandle: func(plugin, kind string) {
			if mgr != nil {
				mgr.Unhandle(plugin, kind)
			}
		},
		OnAlter: o.Alter,
		Log:     o.Log.With("part", "exthost"),
	})
	if o.SealKey != nil {
		s, err := plugins.NewSigner(ctx, o.Store, o.SealKey)
		if err != nil {
			return nil, err
		}
		r.Signer = s
	}
	sandboxDir := filepath.Join(os.TempDir(), "rookery-exthost")
	if o.StateDir != "" {
		sandboxDir = filepath.Join(o.StateDir, "exthost")
	}
	r.Sandbox = plugins.Sandbox{Bun: o.Bun, Dir: sandboxDir}
	mgr = plugins.New(plugins.Options{Host: r.Host, Platform: o.Platform, Store: o.Store, Parts: o.Parts,
		Signer: r.Signer, WebKeys: o.WebKeys, ModulesDir: o.ModulesDir, Bun: o.Bun, Caller: o.Caller, Sandbox: r.Sandbox,
		Log: o.Log.With("part", "plugins")})
	r.Plugins = mgr
	return r, nil
}

// Link is the extension host's session, for the built-in host halves'
// Go sides.
func (r *Runtime) Link() exthost.Link { return r.Host }

// Run runs the host and the plugins until ctx ends; call it on the
// leader.
func (r *Runtime) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	errc := make(chan error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); errc <- r.Host.Run(ctx) }()
	go func() { defer wg.Done(); errc <- r.Plugins.Run(ctx) }()
	for _, dir := range r.o.Builtin {
		if _, err := r.Plugins.InstallDir(ctx, dir, "builtin", ""); err != nil {
			r.o.Log.Error("cannot install a built-in plugin", "dir", dir, "err", err)
		}
	}
	wg.Wait()
	close(errc)
	var errs []error
	for err := range errc {
		if err != nil && ctx.Err() == nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Facets implements hubctl.Dynamic: the plugins' facets.
func (r *Runtime) Facets() []*node.Facet { return r.Plugins.Facets() }

// Changed implements hubctl.Dynamic.
func (r *Runtime) Changed() <-chan struct{} { return r.Plugins.Changed() }

// Extensions implements hubctl.Dynamic: ref.web with the plugins'
// certificates, and ref.interfaces with the interface documents the
// enabled plugins bring, which the controller adds to Rookery's own.
func (r *Runtime) Extensions(ctx context.Context) (map[string][]byte, error) {
	out := map[string][]byte{}
	b, err := r.Plugins.WebExtension(ctx)
	if err != nil {
		return nil, err
	}
	if b != nil {
		out[hub.WebExtension] = b
	}
	docs, err := r.Plugins.Interfaces(ctx)
	if err != nil {
		return nil, err
	}
	if len(docs) > 0 {
		l := cbor.AppendArrayHead(nil, len(docs))
		for _, d := range docs {
			l = cbor.AppendBytes(l, d)
		}
		out[hub.InterfacesExtension] = l
	}
	return out, nil
}

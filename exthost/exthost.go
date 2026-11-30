// Package exthost runs the extension host: one Bun process, a child of
// rookery serve, that runs the plugins' host halves and the built-in ones
// (the documents' replica among them). Go starts it with the pipe binding
// on its standard input and output and is the session's server (core
// 4.7); the host is the client.
//
// On the pipe session Go serves rookery.exthost@1 (what the host reports:
// logs, job progress, a plugin's worker ending, the job kinds a plugin
// handles; interfaces/exthost.go) and the platform's facets,
// whose caller is read from the call's rookery.token metadata alone: Go
// issues the tokens (Tokens), the host's main thread stamps them, and a
// plugin's worker never holds one. The host serves rookery.ext@1 and the
// facets of the plugins it runs; package plugins drives those.
//
// Host supervises the process: it restarts it with backoff when it ends,
// and on stop it sends GoAway so long streams end, then kills it after a
// grace period.
package exthost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/pipe"
	"github.com/aiviarium/sparrow/go/wire"

	"github.com/aiviarium/rookery/platform/api"
)

// Metadata keys and facet names the host and Go share (host/src/ext.ts).
const (
	TokenKey     = "rookery.token"
	PrincipalKey = "rookery.principal"
	// SpaceKey is the space a call is made in, a UUID: the console sends
	// it, and Go passes it on to a plugin's call once the caller may view
	// that space.
	SpaceKey = "rookery.space"
	ExtFacet     = "rookery.ext"
	HostFacet    = "rookery.exthost"
)

// Link reaches the extension host's session: the built-in host halves'
// Go sides (the documents) call the host through it.
type Link interface {
	// Session waits for the host's current session.
	Session(ctx context.Context) (*session.Session, error)
}

// Options configure a Host.
type Options struct {
	// Command makes the command that runs the host (BundleCommand,
	// SourceCommand). Its standard input and output are the pipe; its
	// standard error is the host's log, and is set to Log when nil.
	Command func(ctx context.Context) (*exec.Cmd, error)
	// Facets builds the platform's facets the host may call, with the
	// caller that reads the token. It is called once.
	Facets func(caller func(context.Context, *session.ServerCall) api.Actor) ([]*node.Facet, error)
	// ServeFacets adds facets of other parts on the pipe session (the
	// documents' rookery.doctable). Their calls come from the host's main
	// thread, never a plugin.
	ServeFacets func() ([]*node.Facet, error)
	// OnSession runs, in its own goroutine, each time a host session is
	// ready: package plugins activates the plugins on it.
	OnSession func(ctx context.Context, s *session.Session)
	// OnExited runs when a plugin's worker ended without being stopped.
	OnExited func(plugin, message string)
	// OnHandle registers a job kind a plugin's server half runs, once
	// the kind is known to be under the plugin's id; OnUnhandle removes
	// one.
	OnHandle   func(plugin string, k JobKind) error
	OnUnhandle func(plugin, kind string)
	// OnAlter changes a collection of a plugin during its migrateData.
	OnAlter func(ctx context.Context, plugin string, a Alter) error
	// Backoff is the first wait before a restart (default 500ms), doubled
	// up to BackoffMax (default 30s); a host that ran a minute starts
	// over.
	Backoff, BackoffMax time.Duration
	// Grace is how long a stopping host has to end its calls after GoAway
	// (default 5s).
	Grace time.Duration
	Log   *slog.Logger
}

// Host is the supervised extension host.
type Host struct {
	o      Options
	log    *slog.Logger
	tokens *Tokens

	mu      sync.Mutex
	sess    *session.Session
	ready   chan struct{} // closed once sess is set; replaced when it ends
	changed chan struct{} // closed and replaced when the session or its peer schema changes
}

// New makes a host; Run starts it.
func New(o Options) *Host {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Backoff <= 0 {
		o.Backoff = 500 * time.Millisecond
	}
	if o.BackoffMax < o.Backoff {
		o.BackoffMax = max(30*time.Second, o.Backoff)
	}
	if o.Grace <= 0 {
		o.Grace = 5 * time.Second
	}
	return &Host{o: o, log: o.Log, tokens: NewTokens(), ready: make(chan struct{}), changed: make(chan struct{})}
}

// Tokens are the tokens the host's calls carry.
func (h *Host) Tokens() *Tokens { return h.tokens }

// Session implements Link.
func (h *Host) Session(ctx context.Context) (*session.Session, error) {
	for {
		h.mu.Lock()
		s, ready := h.sess, h.ready
		h.mu.Unlock()
		if s != nil {
			select {
			case <-s.Done():
			default:
				return s, nil
			}
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return nil, session.Errorf(status.Unavailable, "the extension host is not running")
		}
	}
}

// Current is the host's session now, or nil.
func (h *Host) Current() *session.Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sess
}

// Changed is closed when the session or the facets the host publishes
// change; call it again for the next change.
func (h *Host) Changed() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.changed
}

func (h *Host) signal() {
	h.mu.Lock()
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
}

// Caller reads the actor of a call from its token. A call without a
// known token acts for no one, which the platform's facets refuse.
func (h *Host) Caller(_ context.Context, call *session.ServerCall) api.Actor {
	g, ok := h.tokens.Resolve(TokenOf(call.Metadata()))
	if !ok {
		return api.Actor{}
	}
	return g.Actor()
}

// TokenOf reads the rookery.token metadata key, "" when absent.
func TokenOf(md wire.Metadata) string { return textKey(md, TokenKey) }

// Text reads a text metadata key, "" when absent or not text.
func Text(md wire.Metadata, k string) string { return textKey(md, k) }

func textKey(md wire.Metadata, k string) string {
	v, ok := md[wire.TextKey(k)]
	if !ok {
		return ""
	}
	d := cbor.NewDecoder(v)
	s, err := d.Text()
	if err != nil || !d.Done() {
		return ""
	}
	return s
}

// SetText sets a text metadata key.
func SetText(md wire.Metadata, k, v string) { md[wire.TextKey(k)] = cbor.AppendText(nil, v) }

// Run runs the host until ctx ends, restarting it when it stops.
func (h *Host) Run(ctx context.Context) error {
	if h.o.Command == nil {
		return errors.New("exthost: no command")
	}
	fs, err := h.facets()
	if err != nil {
		return err
	}
	n := node.New(node.Options{SchemaName: "rookery", Version: "1", Logger: h.log,
		Session: func(c *session.Config) {
			c.Linger = h.o.Grace
			prev := c.OnPeerSchemaUpdate
			c.OnPeerSchemaUpdate = func(ctx context.Context, s *session.Session, u *session.PeerSchemaUpdate) error {
				if prev != nil {
					if err := prev(ctx, s, u); err != nil {
						return err
					}
				}
				h.signal()
				return nil
			}
		}})
	for _, f := range fs {
		if _, err := n.Add(ctx, f); err != nil {
			return fmt.Errorf("exthost: facet %s: %w", f.Def.Name, err)
		}
	}
	backoff := h.o.Backoff
	for ctx.Err() == nil {
		started := time.Now()
		err := h.runOnce(ctx, n)
		if ctx.Err() != nil {
			break
		}
		if time.Since(started) > time.Minute {
			backoff = h.o.Backoff
		}
		h.log.Warn("the extension host stopped; restarting", "err", err, "after", backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, h.o.BackoffMax)
	}
	return nil
}

func (h *Host) facets() ([]*node.Facet, error) {
	hf, err := h.hostFacet()
	if err != nil {
		return nil, fmt.Errorf("exthost: %s: %w", HostFacet, err)
	}
	out := []*node.Facet{hf}
	if h.o.Facets != nil {
		fs, err := h.o.Facets(h.Caller)
		if err != nil {
			return nil, fmt.Errorf("exthost: the platform's facets: %w", err)
		}
		out = append(out, fs...)
	}
	if h.o.ServeFacets != nil {
		fs, err := h.o.ServeFacets()
		if err != nil {
			return nil, fmt.Errorf("exthost: served facets: %w", err)
		}
		out = append(out, fs...)
	}
	return out, nil
}

// runOnce runs one host process until it ends or ctx does.
func (h *Host) runOnce(ctx context.Context, n *node.Node) error {
	cmd, err := h.o.Command(ctx)
	if err != nil {
		return err
	}
	if cmd.Stderr == nil {
		cmd.Stderr = &logWriter{log: h.log}
	}
	conn, err := pipe.Spawn(cmd, &pipe.Options{KillAfter: h.o.Grace})
	if err != nil {
		return fmt.Errorf("exthost: start: %w", err)
	}
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = n.Serve(hctx, conn, nil)
	cancel()
	if err != nil {
		_ = conn.Close(status.Internal, "handshake failed")
		_ = conn.Wait()
		return fmt.Errorf("exthost: handshake: %w", err)
	}
	s := n.Session()
	h.log.Info("the extension host is running", "pid", cmd.Process.Pid)
	h.mu.Lock()
	h.sess = s
	close(h.ready)
	h.mu.Unlock()
	h.signal()
	if h.o.OnSession != nil {
		go h.o.OnSession(ctx, s)
	}
	select {
	case <-s.Done():
	case <-ctx.Done():
		// GoAway ends the host's long streams; it has Grace to finish.
		s.GoAway(status.GoingAway, "rookery serve is stopping", nil)
		select {
		case <-s.Done():
		case <-time.After(h.o.Grace):
		}
		s.Close(status.GoingAway, "rookery serve is stopping")
	}
	_ = conn.Close(status.GoingAway, "session ended")
	werr := conn.Wait()
	h.mu.Lock()
	h.sess = nil
	h.ready = make(chan struct{})
	h.mu.Unlock()
	h.tokens.Clear()
	h.signal()
	if err := s.Err(); err != nil {
		return err
	}
	return werr
}

// logWriter sends the host's standard error to the log, a line each.
type logWriter struct {
	log *slog.Logger
	mu  sync.Mutex
	buf []byte
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := strings.IndexByte(string(w.buf), '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimSpace(string(w.buf[:i])); line != "" {
			w.log.Info(line, "from", "exthost")
		}
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 64<<10 {
		w.log.Info(string(w.buf), "from", "exthost")
		w.buf = nil
	}
	return len(p), nil
}

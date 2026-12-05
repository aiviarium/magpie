// Package replica runs the live documents' replica: one Bun process, a
// child of magpie serve, running the embedded bundle of packages/replica.
// Go starts it with the pipe binding on its standard input and output and
// is the session's server; it serves the replica magpie.doctable, and the
// replica publishes magpie.replica.documents, which package documents
// calls through Session.
//
// Replica supervises the process: it restarts it with backoff when it
// ends, and on stop it sends GoAway so long streams end, then kills it
// after a grace period.
package replica

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/transport/pipe"
)

// bundle is packages/replica built by `make replica-bundle`; CI checks
// that it matches the sources.
//
//go:embed bundle/main.js
var bundle []byte

// BunVersion is the Bun the replica is built and tested with, which
// `magpie server install` puts in place; an older one is refused.
const BunVersion = "1.4.3"

// Options configure a Replica.
type Options struct {
	// Bun is the bun to run the replica with.
	Bun string
	// Dir is where the bundle is written, under a name of its hash.
	Dir string
	// Table builds magpie.doctable, which the replica calls back.
	Table func() (*node.Facet, error)
	// Env is added to the replica's environment, such as tuning for
	// tests (MAGPIE_DOC_TUNING).
	Env []string
	// Backoff is the first wait before a restart (default 1s), doubled up
	// to BackoffMax (default 1 min); a replica that ran a minute starts
	// over.
	Backoff, BackoffMax time.Duration
	// Grace is how long a stopping replica has to end its calls after
	// GoAway (default 5s).
	Grace time.Duration
	Log   *slog.Logger
}

// Replica is the supervised replica; it implements documents.Link.
type Replica struct {
	o   Options
	log *slog.Logger

	mu    sync.Mutex
	sess  *session.Session
	ready chan struct{} // closed once sess is set; replaced when it ends
}

// New makes a replica; Run starts it.
func New(o Options) *Replica {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Backoff <= 0 {
		o.Backoff = time.Second
	}
	if o.BackoffMax < o.Backoff {
		o.BackoffMax = max(time.Minute, o.Backoff)
	}
	if o.Grace <= 0 {
		o.Grace = 5 * time.Second
	}
	return &Replica{o: o, log: o.Log, ready: make(chan struct{})}
}

// CheckBun reports whether bun is there and BunVersion or newer.
func CheckBun(bun string) error {
	if bun == "" {
		return errors.New("live documents need Bun (documents.bun in server.json)")
	}
	out, err := exec.Command(bun, "--version").Output()
	if err != nil {
		return fmt.Errorf("live documents need Bun: %s --version: %w", bun, err)
	}
	if v := strings.TrimSpace(string(out)); older(v, BunVersion) {
		return fmt.Errorf("live documents need Bun %s or newer; %s is %s", BunVersion, bun, v)
	}
	return nil
}

// older compares dotted versions number by number.
func older(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(strings.TrimFunc(pa[i], func(r rune) bool { return r < '0' || r > '9' }))
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

// Session waits for the replica's current session.
func (r *Replica) Session(ctx context.Context) (*session.Session, error) {
	for {
		r.mu.Lock()
		s, ready := r.sess, r.ready
		r.mu.Unlock()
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
			return nil, session.Errorf(status.Unavailable, "the live documents' replica is not running")
		}
	}
}

// Run runs the replica until ctx ends, restarting it when it stops.
func (r *Replica) Run(ctx context.Context) error {
	main, err := r.extract()
	if err != nil {
		return fmt.Errorf("replica: writing the bundle: %w", err)
	}
	table, err := r.o.Table()
	if err != nil {
		return fmt.Errorf("replica: %w", err)
	}
	n := node.New(node.Options{SchemaName: "magpie", Version: "1", Logger: r.log,
		Session: func(c *session.Config) { c.Linger = r.o.Grace }})
	if _, err := n.Add(ctx, table); err != nil {
		return fmt.Errorf("replica: facet %s: %w", table.Def.Name, err)
	}
	backoff := r.o.Backoff
	for ctx.Err() == nil {
		started := time.Now()
		err := r.runOnce(ctx, n, main)
		if ctx.Err() != nil {
			break
		}
		if time.Since(started) > time.Minute {
			backoff = r.o.Backoff
		}
		r.log.Warn("the live documents' replica stopped; restarting", "err", err, "after", backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, r.o.BackoffMax)
	}
	return nil
}

// extract writes the bundle to Dir under a name of its hash, unless it is
// there.
func (r *Replica) extract() (string, error) {
	sum := sha256.Sum256(bundle)
	p := filepath.Join(r.o.Dir, "replica-"+hex.EncodeToString(sum[:8])+".js")
	if b, err := os.ReadFile(p); err == nil && sha256.Sum256(b) == sum {
		return p, nil
	}
	if err := os.MkdirAll(r.o.Dir, 0o755); err != nil {
		return "", err
	}
	tmp := p + ".new"
	if err := os.WriteFile(tmp, bundle, 0o644); err != nil {
		return "", err
	}
	return p, os.Rename(tmp, p)
}

// runOnce runs one replica process until it ends or ctx does.
func (r *Replica) runOnce(ctx context.Context, n *node.Node, main string) error {
	// Not CommandContext: the replica is ended after GoAway and a grace
	// period.
	cmd := exec.Command(r.o.Bun, "run", "--no-install", main)
	cmd.Dir = filepath.Dir(main)
	// The server's own environment, its database URL among it, is not the
	// replica's business.
	cmd.Env = append([]string{"NO_COLOR=1", "PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.TempDir()}, r.o.Env...)
	cmd.Stderr = &logWriter{log: r.log}
	conn, err := pipe.Spawn(cmd, &pipe.Options{KillAfter: r.o.Grace})
	if err != nil {
		return fmt.Errorf("replica: start: %w", err)
	}
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = n.Serve(hctx, conn, nil)
	cancel()
	if err != nil {
		_ = conn.Close(status.Internal, "handshake failed")
		_ = conn.Wait()
		return fmt.Errorf("replica: handshake: %w", err)
	}
	s := n.Session()
	r.log.Info("the live documents' replica is running", "pid", cmd.Process.Pid)
	r.mu.Lock()
	r.sess = s
	close(r.ready)
	r.mu.Unlock()
	select {
	case <-s.Done():
	case <-ctx.Done():
		// GoAway ends the replica's long streams; it has Grace to finish.
		s.GoAway(status.GoingAway, "magpie serve is stopping", nil)
		select {
		case <-s.Done():
		case <-time.After(r.o.Grace):
		}
		s.Close(status.GoingAway, "magpie serve is stopping")
	}
	_ = conn.Close(status.GoingAway, "session ended")
	werr := conn.Wait()
	r.mu.Lock()
	r.sess = nil
	r.ready = make(chan struct{})
	r.mu.Unlock()
	if err := s.Err(); err != nil {
		return err
	}
	return werr
}

// logWriter sends the replica's standard error to the log, a line each.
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
			w.log.Info(line, "from", "replica")
		}
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 64<<10 {
		w.log.Info(string(w.buf), "from", "replica")
		w.buf = nil
	}
	return len(p), nil
}

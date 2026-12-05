// Package slicectl is Magpie as the controller of its slice of a Sparrow
// hub (hub-admin slices): it signs in with its own Ed25519 key, keeps node
// magpie's link credential among the slice's secrets, commits the slice's
// document (node magpie and the grants on magpie.* for the configured
// groups) when it differs from the applied one, and dials in as node
// magpie. It never touches the hub's own document: a hub administrator
// defines the slice and grants the key manage on its facet.
//
// A commit is confirmed only once node magpie has dialed in under it, so a
// document that would lock Magpie out rolls back by itself.
package slicectl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aiviarium/sparrow/go/admin"
	"github.com/aiviarium/sparrow/go/adminiface"
	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/keyauth"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/wire"
)

// Connect connects a node to the hub: trusted for node magpie, which
// presents its link credential, and not for the controller's client
// session.
type Connect func(ctx context.Context, n *node.Node, trusted bool) error

// Options configure a Controller.
type Options struct {
	Connect Connect
	// Key is the controller's key; Audience the hub's identity it signs
	// for (keyauth.Audience of the hub's endpoint).
	Key      *keyauth.Key
	Audience string
	// Slice is the slice's ID; Node the node it puts there (magpie).
	Slice, Node string
	// LinkSecret names the slice secret that holds LinkCredential, the
	// credential node Node dials in with.
	LinkSecret, LinkCredential string
	// Admins and Members are the groups granted manage and use on
	// Node's facets, Node + ".*".
	Admins, Members []string
	// Facets are what node Node publishes, with Interfaces, their
	// documents.
	Facets     []*node.Facet
	Interfaces []*schema.Interface
	// ConfirmWithin is the commit's window (default 10 s); Timeout bounds
	// one dial, handshake or admin call (default 10 s); Retry is the wait
	// while the hub has no slice for the key (default 30 s); Warn how
	// often that is logged (default a minute).
	ConfirmWithin, Timeout, Retry, Warn time.Duration
	Session                             func(*session.Config)
	Log                                 *slog.Logger
	// OnChange, if set, is called with the status after every change.
	OnChange func(Status)
}

// Status is the link as `magpie server status` shows it.
type Status struct {
	Linked bool
	// Since is when the link came up, or was last lost.
	Since    time.Time
	Revision uint64
	// Problem says what keeps Magpie from the hub, for its administrator.
	Problem string
}

// Controller runs the slice and node magpie.
type Controller struct {
	o     Options
	log   *slog.Logger
	ready chan struct{}
	once  sync.Once

	mu     sync.Mutex
	st     Status
	warned time.Time
}

// New makes a controller. Run starts it.
func New(o Options) *Controller {
	if o.ConfirmWithin <= 0 {
		o.ConfirmWithin = 10 * time.Second
	}
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Second
	}
	if o.Retry <= 0 {
		o.Retry = 30 * time.Second
	}
	if o.Warn <= 0 {
		o.Warn = time.Minute
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Controller{o: o, log: log, ready: make(chan struct{})}
}

// Status reports the link.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.st
}

func (c *Controller) notify() {
	if c.o.OnChange != nil {
		c.o.OnChange(c.Status())
	}
}

// Ready is closed once node magpie first dialed in.
func (c *Controller) Ready() <-chan struct{} { return c.ready }

// Principal is the controller's principal at the hub, key:<fingerprint>.
func (c *Controller) Principal() string { return c.o.Key.Principal() }

// Desired is the slice's document: node Node dialing in with LinkSecret,
// use for the members and manage for the admins on Node.*.
func (c *Controller) Desired() *admin.Config {
	target := c.o.Node + ".*"
	cfg := &admin.Config{Nodes: map[string]*admin.NodeConfig{c.o.Node: {Link: admin.DialIn(c.o.LinkSecret)}}}
	for _, g := range c.o.Members {
		cfg.Grants = append(cfg.Grants, admin.Grant{Principal: g, Target: target, Level: admin.LevelUse})
	}
	for _, g := range c.o.Admins {
		cfg.Grants = append(cfg.Grants, admin.Grant{Principal: g, Target: target, Level: admin.LevelManage})
	}
	return cfg
}

// errNoSlice means the key reaches no slice facet.
var errNoSlice = errors.New("no slice")

// Run holds the slice and the link until ctx ends.
func (c *Controller) Run(ctx context.Context) error {
	backoff := 500 * time.Millisecond
	for ctx.Err() == nil {
		err := c.link(ctx)
		c.mu.Lock()
		if c.st.Linked {
			c.st.Since = time.Now()
		}
		c.st.Linked = false
		c.mu.Unlock()
		c.notify()
		if ctx.Err() != nil {
			break
		}
		wait := backoff
		if errors.Is(err, errNoSlice) {
			wait = c.o.Retry
		} else {
			c.setProblem(err.Error())
			c.log.Warn("the hub link ended; dialing again", "err", err, "in", wait)
			if backoff *= 2; backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	return ctx.Err()
}

func (c *Controller) setProblem(p string) {
	c.mu.Lock()
	c.st.Problem = p
	c.mu.Unlock()
	c.notify()
}

func (c *Controller) call(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.o.Timeout)
}

// control opens the controller's session and its client of the slice's
// facet.
func (c *Controller) control(ctx context.Context) (*node.Node, *admin.Client, error) {
	n := node.New(node.Options{Auth: c.o.Key.Auth(c.o.Audience, time.Now()), Session: c.o.Session, Logger: c.log})
	dctx, cancel := c.call(ctx)
	defer cancel()
	if err := c.o.Connect(dctx, n, false); err != nil {
		if session.Code(err) == status.Unauthenticated {
			return nil, nil, fmt.Errorf("the hub refuses the controller key %s: %w", c.Principal(), err)
		}
		return nil, nil, fmt.Errorf("connect to the hub: %w", err)
	}
	sess := n.Session()
	if sess == nil {
		return nil, nil, errors.New("the controller's connection to the hub closed at once")
	}
	ac, err := admin.NewClient(sess, adminiface.SliceFacetPrefix+c.o.Slice)
	if err != nil {
		n.Close()
		c.noSlice()
		return nil, nil, errNoSlice
	}
	return n, ac, nil
}

// Missing says what a hub's administrator adds to the hub's document so
// that principal controls slice, which holds the facets of node.
func Missing(slice, node, principal string) string {
	return fmt.Sprintf("the hub has no slice %s for key %s, or no grant on it: ask its administrator to add "+
		`"slices": {"%s": {"scope": ["%s.*"]}} and the grant ["%s", "%s%s", "manage"] to the hub's document`,
		slice, principal, slice, node, principal, adminiface.SliceFacetPrefix, slice)
}

// noSlice records and, once per Warn, logs what the hub's administrator
// has to add.
func (c *Controller) noSlice() {
	p := Missing(c.o.Slice, c.o.Node, c.Principal())
	c.mu.Lock()
	c.st.Problem = p
	warn := time.Since(c.warned) >= c.o.Warn
	if warn {
		c.warned = time.Now()
	}
	c.mu.Unlock()
	c.notify()
	if warn {
		c.log.Warn(p)
	}
}

// link makes one hub link and holds it until it ends.
func (c *Controller) link(ctx context.Context) error {
	ctl, ac, err := c.control(ctx)
	if err != nil {
		return err
	}
	defer ctl.Close()
	rev, err := c.commit(ctx, ac)
	if err != nil {
		return err
	}
	n, err := c.dial(ctx)
	if err != nil {
		if rev != 0 {
			c.rollback(ctx, ac, rev)
		}
		return fmt.Errorf("dial in as node %s: %w", c.o.Node, err)
	}
	defer n.Close()
	if rev != 0 {
		cctx, cancel := c.call(ctx)
		err := ac.Confirm(cctx, rev)
		cancel()
		if err != nil {
			return fmt.Errorf("confirm revision %d of slice %s: %w", rev, c.o.Slice, err)
		}
		c.log.Info("committed the slice's document", "slice", c.o.Slice, "revision", rev)
	}
	c.mu.Lock()
	c.st.Linked, c.st.Since, c.st.Problem = true, time.Now(), ""
	if rev != 0 {
		c.st.Revision = rev
	}
	c.mu.Unlock()
	c.notify()
	c.once.Do(func() { close(c.ready) })
	c.log.Info("dialed in to the hub", "node", c.o.Node, "slice", c.o.Slice)
	return c.hold(ctx, ctl, ac, n)
}

// hold serves the link and puts the slice's document back whenever
// someone else changes it, until either session ends.
func (c *Controller) hold(ctx context.Context, ctl *node.Node, ac *admin.Client, n *node.Node) error {
	// A node whose connection closed has no session: take each once.
	ns, cs := n.Session(), ctl.Session()
	if ns == nil {
		return errors.New("node " + c.o.Node + "'s session ended")
	}
	if cs == nil {
		return errors.New("the controller's session ended")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w, err := ac.Watch(ctx)
	if err != nil {
		return fmt.Errorf("watch slice %s: %w", c.o.Slice, err)
	}
	defer w.Close()
	events := make(chan *admin.Event)
	ended := make(chan error, 1)
	go func() {
		for {
			e, err := w.Next(ctx)
			if err != nil {
				ended <- err
				return
			}
			select {
			case events <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ns.Done():
			return errors.New("node " + c.o.Node + "'s session ended")
		case <-cs.Done():
			return errors.New("the controller's session ended")
		case err := <-ended:
			return fmt.Errorf("the slice's watch ended: %w", err)
		case e := <-events:
			if e.Revision == nil || e.Revision.State != admin.Confirmed {
				continue
			}
			rev, err := c.commit(ctx, ac)
			if err != nil {
				c.log.Warn("cannot put the slice's document back", "err", err)
				continue
			}
			if rev == 0 {
				continue
			}
			// The node is dialed in already: it must still be once the
			// hub applied the revision, which a read after it shows.
			cctx, cancel := c.call(ctx)
			_, err = ac.Get(cctx)
			if err == nil && isDone(ns.Done()) {
				err = errors.New("node " + c.o.Node + " lost its session under the new document")
			}
			if err != nil {
				cancel()
				c.rollback(ctx, ac, rev)
				return err
			}
			err = ac.Confirm(cctx, rev)
			cancel()
			if err != nil {
				return fmt.Errorf("confirm revision %d of slice %s: %w", rev, c.o.Slice, err)
			}
			c.mu.Lock()
			c.st.Revision = rev
			c.mu.Unlock()
			c.notify()
			c.log.Info("put the slice's document back", "slice", c.o.Slice, "revision", rev)
		}
	}
}

// commit stores the link credential when the slice lacks it, and commits
// the desired document when the applied one differs, unconfirmed. It
// returns the pending revision, or 0 when nothing changed.
func (c *Controller) commit(ctx context.Context, ac *admin.Client) (uint64, error) {
	cctx, cancel := c.call(ctx)
	defer cancel()
	have, err := ac.ListSecrets(cctx)
	if err != nil {
		return 0, fmt.Errorf("list the slice's secrets: %w", err)
	}
	known := false
	for _, s := range have {
		known = known || s == c.o.LinkSecret
	}
	if !known {
		if err := ac.SetSecret(cctx, c.o.LinkSecret, []byte(c.o.LinkCredential)); err != nil && session.Code(err) != status.AlreadyExists {
			return 0, fmt.Errorf("store node %s's link credential: %w", c.o.Node, err)
		}
	}
	for {
		snap, err := ac.Get(cctx)
		if err != nil {
			return 0, fmt.Errorf("read slice %s: %w", c.o.Slice, err)
		}
		want := c.Desired()
		if snap.State != admin.Pending && snap.Config.Equal(want) {
			c.mu.Lock()
			c.st.Revision = snap.Revision
			c.mu.Unlock()
			c.notify()
			return 0, nil
		}
		if snap.State == admin.Pending {
			// Someone's commit is in its window; it ends either way.
			select {
			case <-cctx.Done():
				return 0, fmt.Errorf("slice %s holds a pending commit: %w", c.o.Slice, cctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		rev, err := ac.Commit(cctx, snap.Revision, want, uint64(c.o.ConfirmWithin/time.Millisecond))
		if err != nil {
			if ps := admin.ProblemsOf(err); len(ps) > 0 {
				return 0, fmt.Errorf("the hub refuses slice %s's document: %v", c.o.Slice, ps)
			}
			if session.Code(err) == status.Aborted {
				continue
			}
			return 0, fmt.Errorf("commit slice %s: %w", c.o.Slice, err)
		}
		return rev, nil
	}
}

// dial connects node Node with its link credential and its facets.
func (c *Controller) dial(ctx context.Context) (*node.Node, error) {
	n := node.New(node.Options{ID: c.o.Node, Auth: &wire.Auth{Scheme: "link", Credentials: cbor.AppendText(nil, c.o.LinkCredential)},
		Session: c.o.Session, Logger: c.log, Interfaces: c.o.Interfaces})
	for _, f := range c.o.Facets {
		if _, err := n.Add(ctx, f); err != nil {
			return nil, err
		}
	}
	dctx, cancel := c.call(ctx)
	defer cancel()
	if err := c.o.Connect(dctx, n, true); err != nil {
		return nil, err
	}
	return n, nil
}

func isDone(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (c *Controller) rollback(ctx context.Context, ac *admin.Client, rev uint64) {
	cctx, cancel := c.call(ctx)
	defer cancel()
	if _, err := ac.Rollback(cctx, rev); err != nil && session.Code(err) != status.NotFound {
		c.log.Warn("cannot roll back an unconfirmed revision; the hub will at its deadline", "revision", rev, "err", err)
	}
}

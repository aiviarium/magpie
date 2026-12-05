// Package hubtest runs a Sparrow hub in memory for tests: people sign in
// with static tokens, programs with keys, and nodes connect over
// Sparrow's in-memory binding. Its administrator defines the slices.
package hubtest

import (
	"context"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/admin"
	"github.com/aiviarium/sparrow/go/adminiface"
	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/hub"
	"github.com/aiviarium/sparrow/go/names"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/wire"
)

// The hub's people, by their static tokens.
const (
	Issuer         = "login.example.test"
	BootstrapToken = "bootstrap-credential"
	AdminToken     = "ada-token"
	MemberToken    = "mo-token"
	NobodyToken    = "nobody-token"
)

// Their principals and groups.
var (
	AdminPrincipal  = names.PersonPrincipal(Issuer, "ada")
	MemberPrincipal = names.PersonPrincipal(Issuer, "mo")
	AdminGroup      = names.IssuerGroup(Issuer, "admin")
	MemberGroup     = names.IssuerGroup(Issuer, "member")
)

// Hub is a hub in memory.
type Hub struct {
	T   testing.TB
	Ctx context.Context
	Hub *hub.Hub
}

// New starts a hub that ends with the test.
func New(t testing.TB, ctx context.Context) *Hub {
	t.Helper()
	store, err := admin.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h, err := hub.New(hub.Options{
		Store:     store,
		Bootstrap: []hub.Credential{{Token: BootstrapToken, Principal: "user:bootstrap"}},
		Tokens: []hub.Credential{
			{Token: AdminToken, Principal: AdminPrincipal, Groups: []string{AdminGroup}},
			{Token: MemberToken, Principal: MemberPrincipal, Groups: []string{MemberGroup}},
			{Token: NobodyToken, Principal: names.PersonPrincipal(Issuer, "nobody")},
		},
		Keys:           true,
		ConnectTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close(2 * time.Second) })
	return &Hub{T: t, Ctx: ctx, Hub: h}
}

// Connect connects a node to the hub in memory.
func (h *Hub) Connect(ctx context.Context, n *node.Node, trusted bool) error {
	c, s := mem.Pipe(mem.Options{})
	go h.Hub.ServeConn(h.Ctx, s)
	return n.Connect(ctx, c, trusted)
}

// Client connects a client with a static token, closed with the test.
func (h *Hub) Client(token string) *node.Node {
	h.T.Helper()
	return h.client(token, nil)
}

// ClientSeeing connects a client with a static token once the hub shows
// it facet. A node that has just dialed in may reach the hub's schema a
// moment after its dial returns; the hub then sends its clients a
// schema update.
func (h *Hub) ClientSeeing(token, facet string) *node.Node {
	h.T.Helper()
	changed := make(chan struct{}, 1)
	n := h.client(token, func(c *session.Config) {
		c.OnPeerSchemaUpdate = func(context.Context, *session.Session, *session.PeerSchemaUpdate) error {
			select {
			case changed <- struct{}{}:
			default:
			}
			return nil
		}
	})
	for !Sees(n, facet) {
		select {
		case <-changed:
		case <-h.Ctx.Done():
			h.T.Fatalf("the hub does not show %s to the holder of %s", facet, token)
		}
	}
	return n
}

func (h *Hub) client(token string, cfg func(*session.Config)) *node.Node {
	h.T.Helper()
	n := node.New(node.Options{Auth: &wire.Auth{Scheme: "bearer", Credentials: cbor.AppendText(nil, token)}, Session: cfg})
	if err := h.Connect(h.Ctx, n, false); err != nil {
		h.T.Fatal(err)
	}
	h.T.Cleanup(n.Close)
	return n
}

// Admin is the hub administrator's client of a facet of sparrow.hub.admin:
// the hub's own ("") or a slice's (sparrow.hub.slice.<id>).
func (h *Hub) Admin(facet string) *admin.Client {
	h.T.Helper()
	ac, err := admin.NewClient(h.Client(BootstrapToken).Session(), facet)
	if err != nil {
		h.T.Fatal(err)
	}
	return ac
}

// Commit changes the hub's own document as its administrator, and
// confirms it.
func (h *Hub) Commit(change func(*admin.Config)) {
	h.T.Helper()
	ac := h.Admin("")
	snap, err := ac.Get(h.Ctx)
	if err != nil {
		h.T.Fatal(err)
	}
	cfg := snap.Config
	if cfg == nil {
		cfg = &admin.Config{}
	}
	change(cfg)
	rev, err := ac.Commit(h.Ctx, snap.Revision, cfg, 5000)
	if err != nil {
		h.T.Fatal(err)
	}
	if err := ac.Confirm(h.Ctx, rev); err != nil {
		h.T.Fatal(err)
	}
}

// Slices defines the slices with scope <id>.*, and grants controller
// manage on the facet of the first.
func (h *Hub) Slices(controller string, ids ...string) {
	h.T.Helper()
	h.Commit(func(c *admin.Config) {
		c.Slices = map[string]*admin.Slice{}
		for _, id := range ids {
			c.Slices[id] = &admin.Slice{Scope: []string{id + ".*"}}
		}
		c.Grants = append(c.Grants, admin.Grant{Principal: controller, Target: adminiface.SliceFacetPrefix + ids[0], Level: admin.LevelManage})
	})
}

// Sees reports whether a session sees a facet.
func Sees(n *node.Node, facet string) bool { return n.Session().PeerFacet(facet) != nil }

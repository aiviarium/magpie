package slicectl_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/admin"
	"github.com/aiviarium/sparrow/go/adminiface"
	"github.com/aiviarium/sparrow/go/keyauth"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/api/apitest"
	"github.com/aiviarium/magpie/facets"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/internal/hubtest"
	"github.com/aiviarium/magpie/slicectl"
)

// A hub in memory whose document defines slices magpie and acme, and
// Magpie's facets on a fake platform.

const linkCred = "a-made-up-link-credential"

type env struct {
	*hubtest.Hub
	t   *testing.T
	key *keyauth.Key
	// connect, if set, replaces the hub's Connect.
	connect slicectl.Connect
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	key, err := keyauth.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return &env{Hub: hubtest.New(t, ctx), t: t, key: key}
}

func (e *env) controller(onChange func(slicectl.Status)) *slicectl.Controller {
	e.t.Helper()
	fs, err := facets.Build(facets.Deps{Platform: apitest.NewFake().Open(), Caller: func(_ context.Context, call *session.ServerCall) api.Actor {
		p, _ := call.Principal()
		return api.Actor{Principal: p}
	}})
	if err != nil {
		e.t.Fatal(err)
	}
	connect := e.connect
	if connect == nil {
		connect = e.Connect
	}
	return slicectl.New(slicectl.Options{Connect: connect, Key: e.key, Slice: "magpie", Node: "magpie",
		LinkSecret: "magpie-link", LinkCredential: linkCred, Admins: []string{hubtest.AdminGroup}, Members: []string{hubtest.MemberGroup},
		Facets: fs, Interfaces: interfaces.Docs(interfaces.All()...),
		ConfirmWithin: 3 * time.Second, Timeout: 3 * time.Second, Retry: 20 * time.Millisecond, OnChange: onChange})
}

func (e *env) run(c *slicectl.Controller) (stop func()) {
	ctx, cancel := context.WithCancel(e.Ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Run(ctx)
	}()
	stop = func() {
		cancel()
		<-done
	}
	e.t.Cleanup(stop)
	return stop
}

func (e *env) ready(c *slicectl.Controller) {
	e.t.Helper()
	select {
	case <-c.Ready():
	case <-e.Ctx.Done():
		e.t.Fatalf("node magpie never dialed in: %+v", c.Status())
	}
}

func TestSliceController(t *testing.T) {
	e := newEnv(t)
	statuses := make(chan slicectl.Status, 100)
	c := e.controller(func(st slicectl.Status) {
		select {
		case statuses <- st:
		default:
		}
	})
	stop := e.run(c)

	// Without a slice for its key, it says what to add, and waits.
	for st := range statuses {
		if strings.Contains(st.Problem, "has no slice magpie for key "+e.key.Principal()) {
			break
		}
	}
	e.Slices(e.key.Principal(), "magpie", "acme")
	e.ready(c)
	st := c.Status()
	if !st.Linked || st.Problem != "" || st.Revision == 0 {
		t.Fatalf("status once linked: %+v", st)
	}

	// The slice holds node magpie and the grants; acme and the hub's own
	// document are untouched.
	sc := e.Admin(adminiface.SliceFacetPrefix + "magpie")
	snap, err := sc.Get(e.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != admin.Confirmed || !snap.Config.Equal(c.Desired()) {
		t.Fatalf("slice magpie: %+v", snap)
	}
	if hs, err := e.Admin("").Get(e.Ctx); err != nil || len(hs.Config.Slices) != 2 || len(hs.Config.Nodes) != 0 {
		t.Fatalf("the hub's own document: %+v %v", hs, err)
	}

	// A member reaches magpie.users; someone in no group does not see it.
	mo := e.Client(hubtest.MemberToken)
	if !hubtest.Sees(mo, "magpie.users") {
		t.Fatal("a member does not see magpie.users")
	}
	if _, err := mo.Call(e.Ctx, "magpie.users", "Users.me", nil); err != nil {
		t.Fatalf("a member calls magpie.users: %v", err)
	}
	if hubtest.Sees(e.Client(hubtest.NobodyToken), "magpie.users") {
		t.Fatal("someone in no group sees magpie.users")
	}

	// Someone else changes the slice; it is put back.
	w, err := sc.Watch(e.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	srev, err := sc.Commit(e.Ctx, snap.Revision, &admin.Config{Nodes: snap.Config.Nodes}, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.Confirm(e.Ctx, srev); err != nil {
		t.Fatal(err)
	}
	for {
		ev, err := w.Next(e.Ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ev.Revision == nil || ev.Revision.Revision <= srev || ev.Revision.State != admin.Confirmed {
			continue
		}
		if s, err := sc.Get(e.Ctx); err != nil || !s.Config.Equal(c.Desired()) {
			t.Fatalf("the slice after it was put back: %+v %v", s, err)
		}
		break
	}

	// A restart with the same key and credential commits nothing.
	before, _ := sc.Get(e.Ctx)
	stop()
	c2 := e.controller(nil)
	e.run(c2)
	e.ready(c2)
	if after, _ := sc.Get(e.Ctx); after.Revision != before.Revision {
		t.Fatalf("a restart committed revision %d after %d", after.Revision, before.Revision)
	}
	if !hubtest.Sees(e.Client(hubtest.MemberToken), "magpie.users") {
		t.Fatal("a member does not see magpie.users after a restart")
	}
}

// A node whose connection closes as it dials in has no session: the
// controller says so and dials again instead of panicking.
func TestNodeClosedAtOnce(t *testing.T) {
	e := newEnv(t)
	e.Slices(e.key.Principal(), "magpie")
	var once sync.Once
	connect := e.Connect
	e.connect = func(ctx context.Context, n *node.Node, trusted bool) error {
		err := connect(ctx, n, trusted)
		if trusted {
			once.Do(n.Close)
		}
		return err
	}
	problems := make(chan string, 100)
	c := e.controller(func(st slicectl.Status) {
		select {
		case problems <- st.Problem:
		default:
		}
	})
	e.run(c)
	for p := range problems {
		if strings.Contains(p, "session ended") {
			break
		}
	}
	e.ready(c)
}

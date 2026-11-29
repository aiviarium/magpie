// Package apitest checks that an implementation of api.Platform behaves as
// the domain expects. The store on Postgres and the domain's in-memory
// fake both run it, so the fake the domain's tests use cannot drift from
// the real thing.
package apitest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aiviarium/rookery/platform/api"
)

// Backing makes a fresh backend for one test and returns a function that
// opens another handle on that same backend, as a second server process on
// the same database would. Handles are closed by the test's cleanup.
type Backing func(t *testing.T) (open func() api.Platform)

// Run runs every check.
func Run(t *testing.T, backing Backing) {
	t.Run("Hosts", func(t *testing.T) { t.Parallel(); hosts(t, backing(t)()) })
	t.Run("Secrets", func(t *testing.T) { t.Parallel(); secrets(t, backing(t)()) })
	t.Run("Settings", func(t *testing.T) { t.Parallel(); settings(t, backing(t)()) })
	t.Run("HubLinks", func(t *testing.T) { t.Parallel(); hubLinks(t, backing(t)()) })
	t.Run("Grants", func(t *testing.T) { t.Parallel(); grants(t, backing(t)()) })
	t.Run("Leader", func(t *testing.T) { t.Parallel(); leader(t, backing(t)) })
	t.Run("Changes", func(t *testing.T) { t.Parallel(); changes(t, backing(t)) })
	RunMesh(t, backing)
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func hosts(t *testing.T, p api.Platform) {
	c := ctx(t)
	h := p.Hosts()
	page, err := h.List(c, api.HostQuery{})
	must(t, err)
	if len(page.Hosts) != 0 || page.Next != "" {
		t.Fatalf("a new platform has hosts: %+v", page)
	}
	if _, err := h.Create(c, api.Host{Name: "x", Type: "toaster"}); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a bad type: %v", err)
	}
	var made []api.Host
	for i, n := range []string{"delta", "alpha", "charlie", "bravo", "echo"} {
		typ := api.HostManaged
		if i%2 == 1 {
			typ = api.HostNode
		}
		hh, err := h.Create(c, api.Host{Name: n, Type: typ, Labels: map[string]string{"n": fmt.Sprint(i % 2)}})
		must(t, err)
		if hh.ID == ([16]byte{}) || hh.CreatedAt.IsZero() {
			t.Fatalf("create fills in no id or time: %+v", hh)
		}
		if hh.ID[6]>>4 != 7 {
			t.Fatalf("the id is not a UUIDv7: %x", hh.ID)
		}
		made = append(made, hh)
	}
	if _, err := h.Create(c, api.Host{Name: "alpha", Type: api.HostManaged}); !errors.Is(err, api.ErrExists) {
		t.Fatalf("a second alpha: %v", err)
	}
	var names []string
	q := api.HostQuery{Limit: 2}
	for {
		pg, err := h.List(c, q)
		must(t, err)
		for _, x := range pg.Hosts {
			names = append(names, x.Name)
		}
		if pg.Next == "" {
			break
		}
		q.After = pg.Next
	}
	if fmt.Sprint(names) != "[alpha bravo charlie delta echo]" {
		t.Fatalf("pages by name: %v", names)
	}
	pg, err := h.List(c, api.HostQuery{Types: []api.HostType{api.HostNode}})
	must(t, err)
	if len(pg.Hosts) != 2 || pg.Hosts[0].Name != "alpha" {
		t.Fatalf("by type: %+v", pg.Hosts)
	}
	pg, err = h.List(c, api.HostQuery{Text: "HAR"})
	must(t, err)
	if len(pg.Hosts) != 1 || pg.Hosts[0].Name != "charlie" {
		t.Fatalf("by text: %+v", pg.Hosts)
	}
	pg, err = h.List(c, api.HostQuery{Labels: map[string]string{"n": "0"}})
	must(t, err)
	if len(pg.Hosts) != 3 {
		t.Fatalf("by label: %+v", pg.Hosts)
	}
	got, err := h.Get(c, made[0].ID)
	must(t, err)
	if got.Name != "delta" || got.Labels["n"] != "0" || !got.CreatedAt.Equal(made[0].CreatedAt) {
		t.Fatalf("get: %+v, made %+v", got, made[0])
	}
	got, err = h.GetByName(c, "echo")
	must(t, err)
	if got.ID != made[4].ID {
		t.Fatalf("by name: %+v", got)
	}
	if got.LastSeenAt != nil {
		t.Fatalf("a new host was seen: %v", got.LastSeenAt)
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	n, err := h.Seen(c, map[[16]byte]time.Time{made[0].ID: at, made[1].ID: at.Add(-time.Hour), {1}: at})
	must(t, err)
	if n != 2 {
		t.Fatalf("seen changed %d hosts, want 2", n)
	}
	n, err = h.Seen(c, map[[16]byte]time.Time{made[0].ID: at.Add(-time.Minute), made[1].ID: at})
	must(t, err)
	if n != 1 {
		t.Fatalf("an earlier time moved a host back: %d changed", n)
	}
	got, err = h.Get(c, made[0].ID)
	must(t, err)
	if got.LastSeenAt == nil || !got.LastSeenAt.Equal(at) {
		t.Fatalf("last seen %v, want %v", got.LastSeenAt, at)
	}
	up, err := h.Update(c, api.Host{ID: made[0].ID, Name: "foxtrot", Labels: map[string]string{"n": "9"}})
	must(t, err)
	if up.Name != "foxtrot" || up.Labels["n"] != "9" || up.Type != made[0].Type || !up.CreatedAt.Equal(made[0].CreatedAt) || up.LastSeenAt == nil {
		t.Fatalf("update: %+v", up)
	}
	if _, err := h.Update(c, api.Host{ID: made[0].ID, Name: "echo"}); !errors.Is(err, api.ErrExists) {
		t.Fatalf("renaming to a name in use: %v", err)
	}
	if _, err := h.Update(c, api.Host{ID: [16]byte{1}, Name: "golf"}); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("updating no host: %v", err)
	}
	must(t, h.Remove(c, made[4].ID))
	if _, err := h.Get(c, made[4].ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("a removed host: %v", err)
	}
	if err := h.Remove(c, made[4].ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("removing twice: %v", err)
	}
}

func secrets(t *testing.T, p api.Platform) {
	c := ctx(t)
	s := p.Secrets()
	if _, err := s.Get(c, "hub", "x"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("missing secret: %v", err)
	}
	must(t, s.Put(c, "hub", "b", []byte("one")))
	must(t, s.Put(c, "hub", "a", []byte("two")))
	must(t, s.Put(c, "other", "a", []byte("three")))
	must(t, s.Put(c, "hub", "b", []byte("four")))
	v, err := s.Get(c, "hub", "b")
	must(t, err)
	if string(v) != "four" {
		t.Fatalf("replaced secret: %q", v)
	}
	names, err := s.List(c, "hub")
	must(t, err)
	if fmt.Sprint(names) != "[a b]" {
		t.Fatalf("names: %v", names)
	}
	must(t, s.Delete(c, "hub", "a"))
	if err := s.Delete(c, "hub", "a"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("deleting twice: %v", err)
	}
	if err := s.Put(c, "", "x", nil); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("no scope: %v", err)
	}
}

func settings(t *testing.T, p api.Platform) {
	c := ctx(t)
	s := p.Settings()
	if _, err := s.Get(c, "hub.url"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("missing setting: %v", err)
	}
	if err := s.Set(c, "x", []byte("{nope")); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("not JSON: %v", err)
	}
	must(t, s.Set(c, "hub.url", []byte(`"wss://a"`)))
	must(t, s.Set(c, "hub.pin", []byte(`"ab"`)))
	must(t, s.Set(c, "other", []byte(`1`)))
	must(t, s.Set(c, "hub.url", []byte(`"wss://b"`)))
	v, err := s.Get(c, "hub.url")
	must(t, err)
	if string(v) != `"wss://b"` {
		t.Fatalf("value: %s", v)
	}
	all, err := s.List(c, "hub.")
	must(t, err)
	if len(all) != 2 || string(all["hub.pin"]) != `"ab"` {
		t.Fatalf("list: %v", all)
	}
	must(t, s.Delete(c, "hub.pin"))
	if err := s.Delete(c, "hub.pin"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("deleting twice: %v", err)
	}
}

func hubLinks(t *testing.T, p api.Platform) {
	c := ctx(t)
	l := p.HubLinks()
	if _, err := l.Get(c, "rookery"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("missing link: %v", err)
	}
	must(t, l.Put(c, api.HubLink{Node: "rookery", SecretName: "rk-1", Credential: []byte("c1")}))
	must(t, l.Put(c, api.HubLink{Node: "host.ab", SecretName: "rk-2", Credential: []byte("c2")}))
	if err := l.Put(c, api.HubLink{Node: "host.cd", SecretName: "rk-1", Credential: []byte("c3")}); !errors.Is(err, api.ErrExists) {
		t.Fatalf("a secret name used twice: %v", err)
	}
	must(t, l.Put(c, api.HubLink{Node: "rookery", SecretName: "rk-3", Credential: []byte("c4")}))
	got, err := l.Get(c, "rookery")
	must(t, err)
	if got.SecretName != "rk-3" || !bytes.Equal(got.Credential, []byte("c4")) || got.CreatedAt.IsZero() {
		t.Fatalf("replaced link: %+v", got)
	}
	all, err := l.List(c)
	must(t, err)
	if len(all) != 2 || all[0].Node != "host.ab" {
		t.Fatalf("list: %+v", all)
	}
	must(t, l.Remove(c, "host.ab"))
	if err := l.Remove(c, "host.ab"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("removing twice: %v", err)
	}
}

func grants(t *testing.T, p api.Platform) {
	c := ctx(t)
	g := p.Grants()
	must(t, g.Put(c, api.Grant{Principal: "user:a", Facet: "rookery.hosts", Level: "use"}))
	must(t, g.Put(c, api.Grant{Principal: "group:ops", Facet: "host.*", Level: "manage"}))
	must(t, g.Put(c, api.Grant{Principal: "user:a", Facet: "rookery.hosts", Level: "view"}))
	if err := g.Put(c, api.Grant{Principal: "user:a", Facet: "x", Level: "own"}); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a bad level: %v", err)
	}
	all, err := g.List(c)
	must(t, err)
	if len(all) != 2 || all[0].Principal != "group:ops" || all[1].Level != "view" {
		t.Fatalf("list: %+v", all)
	}
	must(t, g.Remove(c, api.Grant{Principal: "user:a", Facet: "rookery.hosts"}))
	if err := g.Remove(c, api.Grant{Principal: "user:a", Facet: "rookery.hosts"}); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("removing twice: %v", err)
	}
}

// leader: one holder at a time; a standby takes over after the leader
// releases.
func leader(t *testing.T, open func() api.Platform) {
	c := ctx(t)
	a, b := open(), open()
	la, err := a.Leader().Acquire(c)
	must(t, err)
	got := make(chan api.Lease, 1)
	go func() {
		lb, err := b.Leader().Acquire(c)
		if err == nil {
			got <- lb
		}
	}()
	select {
	case <-got:
		t.Fatal("two leaders at once")
	case <-time.After(300 * time.Millisecond):
	}
	select {
	case <-la.Lost():
		t.Fatal("the lease is lost while held")
	default:
	}
	la.Release()
	select {
	case <-la.Lost():
	case <-time.After(5 * time.Second):
		t.Fatal("a released lease is not lost")
	}
	select {
	case lb := <-got:
		lb.Release()
	case <-time.After(10 * time.Second):
		t.Fatal("the standby did not take over")
	}
	short, cancel := context.WithTimeout(c, 100*time.Millisecond)
	defer cancel()
	lc, err := a.Leader().Acquire(c)
	must(t, err)
	if _, err := b.Leader().Acquire(short); err == nil {
		t.Fatal("acquired while held")
	}
	lc.Release()
}

// changes: a change through one handle reaches subscribers of another.
func changes(t *testing.T, open func() api.Platform) {
	c := ctx(t)
	a, b := open(), open()
	ch := b.Changes().Subscribe(c)
	// Wait until the subscription is live: keep changing until a signal
	// arrives, as a listener may still be connecting.
	deadline := time.After(10 * time.Second)
	for i := 0; ; i++ {
		must(t, a.Grants().Put(c, api.Grant{Principal: "user:x", Facet: fmt.Sprintf("f%d", i), Level: "use"}))
		select {
		case <-ch:
			goto live
		case <-time.After(200 * time.Millisecond):
		case <-deadline:
			t.Fatal("no change notification within 10 s")
		}
	}
live:
	// A grant on a resource goes into the hub's document too (a host's
	// grants are its node's policy), so it is a change.
	for {
		select {
		case <-ch:
			continue
		case <-time.After(100 * time.Millisecond):
		}
		break
	}
	_, err := a.Access().Grant(c, api.ResourceGrant{Resource: "host://0123", Principal: "user:x", Level: api.LevelView})
	must(t, err)
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("a resource grant made no change notification within 5 s")
	}
}

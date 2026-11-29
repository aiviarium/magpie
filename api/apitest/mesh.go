package apitest

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/rookery/platform/api"
)

// RunMesh runs the mesh's checks. Run calls it; it is separate so the
// mesh's part can be run alone.
func RunMesh(t *testing.T, backing Backing) {
	t.Run("MeshAddresses", func(t *testing.T) { t.Parallel(); meshAddresses(t, backing(t)()) })
	t.Run("MeshCertificates", func(t *testing.T) { t.Parallel(); meshCertificates(t, backing(t)()) })
	t.Run("MeshInvites", func(t *testing.T) { t.Parallel(); meshInvites(t, backing(t)()) })
}

func meshAddresses(t *testing.T, p api.Platform) {
	c := ctx(t)
	m := p.Mesh()
	r := api.MeshRange{First: netip.MustParseAddr("10.42.1.1"), Last: netip.MustParseAddr("10.42.1.4")}
	a, err := m.Allocate(c, api.MeshOwner{Kind: api.MeshOwnerHost, ID: "a"}, r)
	must(t, err)
	if a.Address != r.First || a.CreatedAt.IsZero() {
		t.Fatalf("the first allocation is not the lowest address: %+v", a)
	}
	again, err := m.Allocate(c, api.MeshOwner{Kind: api.MeshOwnerHost, ID: "a"}, r)
	must(t, err)
	if again.Address != a.Address {
		t.Fatalf("an owner got a second address: %v then %v", a.Address, again.Address)
	}
	// Owners of different kinds with the same id are different owners.
	b, err := m.Allocate(c, api.MeshOwner{Kind: api.MeshOwnerMachine, ID: "a"}, r)
	must(t, err)
	if b.Address != netip.MustParseAddr("10.42.1.2") {
		t.Fatalf("the second owner got %v", b.Address)
	}
	// Owners allocating at once get distinct addresses.
	var wg sync.WaitGroup
	got := make([]netip.Addr, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			x, err := m.Allocate(c, api.MeshOwner{Kind: api.MeshOwnerHost, ID: fmt.Sprint("p", i)}, r)
			got[i], errs[i] = x.Address, err
		}(i)
	}
	wg.Wait()
	must(t, errors.Join(errs...))
	if got[0] == got[1] {
		t.Fatalf("two owners share %v", got[0])
	}
	if _, err := m.Allocate(c, api.MeshOwner{Kind: api.MeshOwnerHost, ID: "full"}, r); !errors.Is(err, api.ErrFull) {
		t.Fatalf("a full range: %v", err)
	}
	must(t, m.Release(c, api.MeshOwner{Kind: api.MeshOwnerMachine, ID: "a"}))
	if err := m.Release(c, api.MeshOwner{Kind: api.MeshOwnerMachine, ID: "a"}); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("a second release: %v", err)
	}
	if _, err := m.Address(c, api.MeshOwner{Kind: api.MeshOwnerMachine, ID: "a"}); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("a released address: %v", err)
	}
	re, err := m.Allocate(c, api.MeshOwner{Kind: api.MeshOwnerHost, ID: "full"}, r)
	must(t, err)
	if re.Address != netip.MustParseAddr("10.42.1.2") {
		t.Fatalf("a freed address is not reused first: %v", re.Address)
	}
	all, err := m.Addresses(c)
	must(t, err)
	if len(all) != 4 {
		t.Fatalf("%d addresses, want 4", len(all))
	}
	got1, err := m.Address(c, api.MeshOwner{Kind: api.MeshOwnerHost, ID: "a"})
	must(t, err)
	if got1.Address != a.Address || got1.Owner != a.Owner {
		t.Fatalf("Address: %+v", got1)
	}
}

func meshCertificates(t *testing.T, p api.Platform) {
	c := ctx(t)
	m := p.Mesh()
	now := time.Now().UTC().Truncate(time.Second)
	host := api.MeshOwner{Kind: api.MeshOwnerHost, ID: "h1"}
	cert := func(fp string, owner api.MeshOwner, notBefore time.Time, life time.Duration) api.MeshCertificate {
		return api.MeshCertificate{Fingerprint: fp, Owner: owner, Name: "n-" + fp, Address: netip.MustParseAddr("10.42.1.9"),
			Groups: []string{"host"}, CA: "ca1", NotBefore: notBefore, NotAfter: notBefore.Add(life)}
	}
	must(t, m.PutCertificate(c, cert("aa", host, now.Add(-2*time.Hour), time.Hour)))      // expired
	must(t, m.PutCertificate(c, cert("bb", host, now.Add(-time.Hour), 7*24*time.Hour)))   // valid
	must(t, m.PutCertificate(c, cert("cc", host, now.Add(-time.Minute), 7*24*time.Hour))) // newest
	machine := api.MeshOwner{Kind: api.MeshOwnerMachine, ID: "m1"}
	must(t, m.PutCertificate(c, cert("dd", machine, now.Add(-time.Minute), 30*24*time.Hour)))
	if err := m.PutCertificate(c, cert("bb", host, now, time.Hour)); !errors.Is(err, api.ErrExists) {
		t.Fatalf("a fingerprint twice: %v", err)
	}
	got, err := m.Certificate(c, "bb")
	must(t, err)
	if got.Owner != host || got.Address != netip.MustParseAddr("10.42.1.9") || len(got.Groups) != 1 || !got.NotBefore.Equal(now.Add(-time.Hour)) {
		t.Fatalf("Certificate: %+v", got)
	}
	if _, err := m.Certificate(c, "zz"); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("an unknown certificate: %v", err)
	}
	fps := func(pg api.MeshCertPage) string {
		var b bytes.Buffer
		for _, x := range pg.Certificates {
			b.WriteString(x.Fingerprint + " ")
		}
		return b.String()
	}
	pg, err := m.Certificates(c, api.MeshCertQuery{Owner: &host})
	must(t, err)
	if fps(pg) != "cc bb " {
		t.Fatalf("a host's valid certificates, newest first: %q", fps(pg))
	}
	pg, err = m.Certificates(c, api.MeshCertQuery{Owner: &host, Expired: true})
	must(t, err)
	if fps(pg) != "cc bb aa " {
		t.Fatalf("with the expired: %q", fps(pg))
	}
	pg, err = m.Certificates(c, api.MeshCertQuery{Owner: &host, Since: now.Add(-10 * time.Minute)})
	must(t, err)
	if fps(pg) != "cc " {
		t.Fatalf("since: %q", fps(pg))
	}
	// Paging.
	var seen string
	q := api.MeshCertQuery{Expired: true, Limit: 2}
	for {
		pg, err := m.Certificates(c, q)
		must(t, err)
		seen += fps(pg)
		if pg.Next == "" {
			break
		}
		q.After = pg.Next
	}
	if len(seen) != len("cc dd bb aa ") {
		t.Fatalf("pages: %q", seen)
	}
	// Claiming.
	cl, err := m.Claim(c, "dd", "user:ada")
	must(t, err)
	if cl.Principal != "user:ada" {
		t.Fatalf("claim: %+v", cl)
	}
	if _, err := m.Claim(c, "dd", "user:ada"); err != nil {
		t.Fatalf("claiming one's own again: %v", err)
	}
	if _, err := m.Claim(c, "dd", "user:eve"); !errors.Is(err, api.ErrExists) {
		t.Fatalf("claiming another's: %v", err)
	}
	pg, err = m.Certificates(c, api.MeshCertQuery{Principal: "user:ada"})
	must(t, err)
	if fps(pg) != "dd " {
		t.Fatalf("by principal: %q", fps(pg))
	}
	// Revoking: only valid certificates stay on the blocklist.
	rv, err := m.Revoke(c, []string{"aa", "bb", "nope"}, now, "user:ada", "lost")
	must(t, err)
	if len(rv) != 2 {
		t.Fatalf("revoked %d, want 2", len(rv))
	}
	if rv, err := m.Revoke(c, []string{"bb"}, now, "user:ada", "again"); err != nil || len(rv) != 0 {
		t.Fatalf("revoking again: %v %d", err, len(rv))
	}
	got, err = m.Certificate(c, "bb")
	must(t, err)
	if got.RevokedAt == nil || got.RevokedBy != "user:ada" || got.Reason != "lost" {
		t.Fatalf("a revoked certificate: %+v", got)
	}
	bl, err := m.Blocklist(c, now)
	must(t, err)
	if len(bl) != 1 || bl[0].Fingerprint != "bb" {
		t.Fatalf("blocklist: %+v", bl)
	}
}

func meshInvites(t *testing.T, p api.Platform) {
	c := ctx(t)
	m := p.Mesh()
	now := time.Now().UTC().Truncate(time.Second)
	host := [16]byte{9}
	inv := api.MeshInvite{ID: [16]byte{1}, TokenHash: []byte("hash-1"), Kind: "person", Label: "ada's laptop",
		CreatedAt: now, CreatedBy: "user:ada", ExpiresAt: now.Add(24 * time.Hour), Uses: 2, Fingerprint: "f1"}
	must(t, m.PutInvite(c, inv))
	must(t, m.PutInvite(c, api.MeshInvite{ID: [16]byte{2}, TokenHash: []byte("hash-2"), Kind: "host", Label: "web", Host: &host,
		CreatedAt: now.Add(-2 * time.Hour), CreatedBy: "user:ada", ExpiresAt: now.Add(-time.Hour), Uses: 1, Fingerprint: "f2"}))
	if err := m.PutInvite(c, inv); !errors.Is(err, api.ErrExists) {
		t.Fatalf("an invite twice: %v", err)
	}
	got, err := m.InviteByToken(c, []byte("hash-1"))
	must(t, err)
	if got.ID != inv.ID || got.Uses != 2 || got.Label != inv.Label || got.Host != nil || !got.ExpiresAt.Equal(inv.ExpiresAt) {
		t.Fatalf("InviteByToken: %+v", got)
	}
	h, err := m.Invite(c, [16]byte{2})
	must(t, err)
	if h.Host == nil || *h.Host != host {
		t.Fatalf("a host invite: %+v", h)
	}
	list, err := m.Invites(c, now)
	must(t, err)
	if len(list) != 1 || list[0].ID != inv.ID {
		t.Fatalf("Invites lists expired ones: %+v", list)
	}
	if _, err := m.UseInvite(c, [16]byte{2}, now); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("using an expired invite: %v", err)
	}
	// Two uses at once take both; a third finds none.
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range 3 {
		wg.Add(1)
		go func(i int) { defer wg.Done(); _, errs[i] = m.UseInvite(c, inv.ID, now) }(i)
	}
	wg.Wait()
	ok, gone := 0, 0
	for _, e := range errs {
		switch {
		case e == nil:
			ok++
		case errors.Is(e, api.ErrNotFound):
			gone++
		default:
			t.Fatal(e)
		}
	}
	if ok != 2 || gone != 1 {
		t.Fatalf("uses: %d taken, %d refused", ok, gone)
	}
	list, err = m.Invites(c, now)
	must(t, err)
	if len(list) != 0 {
		t.Fatalf("a used-up invite is listed: %+v", list)
	}
	must(t, m.RemoveInvite(c, inv.ID))
	if _, err := m.Invite(c, inv.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("a removed invite: %v", err)
	}
	if err := m.RemoveInvite(c, inv.ID); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("removing twice: %v", err)
	}
}

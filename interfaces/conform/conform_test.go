package conform_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/value"
)

func TestFacetImplementsEveryInterface(t *testing.T) {
	for _, d := range interfaces.All() {
		f := conform.Facet(d, "")
		probe := f.Clone()
		probe.ID = schema.FirstFreeFacetID
		if err := probe.Validate(); err != nil {
			t.Fatalf("%s: %v", d.ID(), err)
		}
		conform.AssertImplements(t, f, d)
		// Error details decode in every facet.
		if f.Type(82) == nil {
			t.Fatalf("%s: no ErrorDetail", d.ID())
		}
		if _, err := value.New(probe); err != nil {
			t.Fatalf("%s: %v", d.ID(), err)
		}
	}
}

func TestImplementsRejects(t *testing.T) {
	d := interfaces.Jobs
	f := conform.Facet(d, "")
	f.Services[0].Methods[0].Input = schema.Named(schema.TypeString)
	if err := conform.Implements(f, d); err == nil {
		t.Fatal("a changed input conforms")
	}
	f = conform.Facet(d, "")
	f.Implements = nil
	if err := conform.Implements(f, d); err == nil {
		t.Fatal("a facet that claims nothing passes")
	}
	f = conform.Facet(d, "")
	f.Implements = interfaces.Events.Hash()
	if err := conform.Implements(f, d); err == nil {
		t.Fatal("a facet claiming another interface passes")
	}
}

func TestBind(t *testing.T) {
	h := session.HandlerFunc(func(ctx context.Context, c *session.ServerCall) (any, error) { return nil, nil })
	all := map[string]session.Handler{}
	for _, m := range conform.Missing(interfaces.Jobs, nil) {
		all[m] = h
	}
	nf, err := conform.Bind(interfaces.Jobs, "", all)
	if err != nil {
		t.Fatal(err)
	}
	conform.AssertImplements(t, nf, interfaces.Jobs)
	if m := conform.Unbound(nf); len(m) != 0 {
		t.Fatalf("unbound: %v", m)
	}
	if _, err := conform.Bind(interfaces.Jobs, "", map[string]session.Handler{"Jobs.nope": h}); err == nil || !strings.Contains(err.Error(), "Jobs.nope") {
		t.Fatalf("unknown method: %v", err)
	}
	if m := conform.Missing(interfaces.Jobs, map[string]session.Handler{"Jobs.get": h}); len(m) != 10 || m[0] != "Jobs.list" {
		t.Fatalf("missing: %v", m)
	}
}

// fatals records what a check would fail a test with.
type fatals struct {
	testing.TB
	msgs []string
}

func (f *fatals) Helper()           {}
func (f *fatals) Fatal(args ...any) { f.msgs = append(f.msgs, fmt.Sprint(args...)) }
func (f *fatals) Fatalf(format string, args ...any) {
	f.msgs = append(f.msgs, fmt.Sprintf(format, args...))
}

// A facet that leaves a declared method without a handler does not pass.
func TestAssertImplementsWantsEveryHandler(t *testing.T) {
	h := session.HandlerFunc(func(ctx context.Context, c *session.ServerCall) (any, error) { return nil, nil })
	nf, err := conform.Bind(interfaces.Jobs, "", map[string]session.Handler{"Jobs.get": h, "Leases.inspect": h})
	if err != nil {
		t.Fatal(err)
	}
	if m := conform.Unbound(nf); len(m) < 2 || m[0] != "Jobs.list" || slices.Contains(m, "Jobs.get") {
		t.Fatalf("unbound: %v", m)
	}
	f := &fatals{TB: t}
	conform.AssertImplements(f, nf, interfaces.Jobs)
	if len(f.msgs) != 1 || !strings.Contains(f.msgs[0], "Jobs.list") {
		t.Fatalf("the check said %q", f.msgs)
	}
}

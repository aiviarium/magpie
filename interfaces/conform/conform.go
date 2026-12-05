// Package conform helps a facet implement a Magpie interface: it derives
// the facet definition from the interface, binds handlers to it by method
// name, and checks in one line that a facet implements an interface, with
// Sparrow's own check (core 6.5).
package conform

import (
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"weak"

	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"
)

// Facet returns a facet definition that implements an interface: its
// types, services and sigils, the core error-detail types its errors carry,
// and implements set to the interface hash. An empty name means the
// interface's name. The facet ID is left 0 for the node to choose.
func Facet(d *interfaces.Def, name string) *schema.Facet {
	iface := d.Interface()
	if name == "" {
		name = iface.Name
	}
	f := &schema.Facet{
		Name: name, Version: iface.Version,
		Types: iface.Types, Services: iface.Services, Sigils: iface.Sigils,
		Implements: d.Hash(), Retired: d.Retired(), Annotations: schema.Annotations{},
	}
	ts, ss := interfaces.ErrorDetailTypes()
	for _, t := range ts {
		if f.Type(t.ID) == nil {
			f.Types = append(f.Types, t)
		}
	}
	for _, s := range ss {
		if f.Sigil(s.ID) == nil {
			f.Sigils = append(f.Sigils, s)
		}
	}
	return f.Canonical()
}

// Implements reports why a facet does not implement an interface: it must
// claim the interface's hash, and conform to it.
func Implements(f *schema.Facet, d *interfaces.Def) error {
	if err := d.Err(); err != nil {
		return err
	}
	if f.Implements == nil {
		return fmt.Errorf("conform: facet %q claims no interface; it should claim %s %x", f.Name, d.ID(), d.Hash())
	}
	if err := schema.VerifyImplements(f, d.Interface()); err != nil {
		return fmt.Errorf("conform: facet %q and %s: %w", f.Name, d.ID(), err)
	}
	return nil
}

// AssertImplements fails the test unless a facet implements an interface.
// The facet is a *schema.Facet, a schema.Facet or a *node.Facet. A
// *node.Facet that Bind built must also have a handler for every method
// the interface declares.
func AssertImplements(t testing.TB, facet any, d *interfaces.Def) {
	t.Helper()
	var f *schema.Facet
	switch v := facet.(type) {
	case *schema.Facet:
		f = v
	case schema.Facet:
		f = &v
	case *node.Facet:
		f = &v.Def
		if m := Unbound(v); len(m) > 0 {
			t.Fatalf("conform: facet %q declares methods of %s that have no handler: %s", v.Def.Name, d.ID(), strings.Join(m, ", "))
		}
	default:
		t.Fatalf("conform: %T is not a facet", facet)
		return
	}
	if err := Implements(f, d); err != nil {
		t.Fatal(err)
	}
}

// unbound holds, for each facet Bind built with methods left without a
// handler, those methods. Its keys are weak, so a facet that is dropped
// takes its entry with it.
var unbound sync.Map // weak.Pointer[node.Facet] -> []string

// Unbound returns the methods of a facet that Bind left without a
// handler, which answer unimplemented, as "Service.method".
func Unbound(f *node.Facet) []string {
	if v, ok := unbound.Load(weak.Make(f)); ok {
		return append([]string(nil), v.([]string)...)
	}
	return nil
}

// Bind builds a node facet that implements an interface, with handlers by
// method name, "Service.method". Methods without a handler answer
// unimplemented, and AssertImplements reports them. A name the interface
// does not have is an error.
//
// Sparrow's node.FacetBuilder assigns type IDs itself and cannot start from
// an interface, so Bind registers the handlers by method ID on a stand-in
// facet and then replaces its definition with Facet(d, name).
func Bind(d *interfaces.Def, name string, handlers map[string]session.Handler) (*node.Facet, error) {
	if err := d.Err(); err != nil {
		return nil, err
	}
	return BindDef(d, Facet(d, name), handlers)
}

// BindDef is Bind for a facet definition that implements d and adds
// types and methods of its own, such as a provisioner's createMachine:
// handlers may name any method of def.
func BindDef(d *interfaces.Def, def *schema.Facet, handlers map[string]session.Handler) (*node.Facet, error) {
	if err := Implements(def, d); err != nil {
		return nil, err
	}
	ids := map[string]uint64{}
	for _, s := range def.Services {
		for _, m := range s.Methods {
			ids[s.Name+"."+m.Name] = m.ID
		}
	}
	var unknown []string
	for n := range handlers {
		if _, ok := ids[n]; !ok {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("conform: %s has no method %s", d.ID(), strings.Join(unknown, ", "))
	}
	b := node.NewFacet(def.Name, def.Version)
	svc := b.Service("bind")
	names := make([]string, 0, len(handlers))
	for n := range handlers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		svc.RawMethod(n, schema.Named(schema.TypeUnit), schema.Named(schema.TypeUnit), handlers[n], node.MethodID(ids[n]))
	}
	nf, err := b.Build()
	if err != nil {
		return nil, err
	}
	nf.Def = *def
	// The node lists the document in sparrow.interfaceDocuments, so the
	// hub can check the facet's claim without holding it.
	nf.Interface = d.Interface()
	if m := Missing(d, handlers); len(m) > 0 {
		key := weak.Make(nf)
		unbound.Store(key, m)
		runtime.AddCleanup(nf, func(k weak.Pointer[node.Facet]) { unbound.Delete(k) }, key)
	}
	return nf, nil
}

// Missing returns the methods of an interface that have no handler, as
// "Service.method", in the interface's order.
func Missing(d *interfaces.Def, handlers map[string]session.Handler) []string {
	var out []string
	for _, s := range d.Interface().Services {
		for _, m := range s.Methods {
			if _, ok := handlers[s.Name+"."+m.Name]; !ok {
				out = append(out, s.Name+"."+m.Name)
			}
		}
	}
	return out
}

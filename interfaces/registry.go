// Package interfaces holds Rookery's Sparrow interface documents: the
// contracts of the host controller, of provisioners, of the domain facets
// of node rookery, and of the platform. Each file defines one interface
// with package idl, on top of Sparrow's schema package.
//
// Everything else is generated from these definitions: the canonical
// encodings, hashes and test vectors in vectors/, and the reference in
// docs/ (go run ./cmd/gen).
package interfaces

import (
	"fmt"
	"strings"
	"sync"

	"github.com/aiviarium/rookery/interfaces/idl"
	"github.com/aiviarium/sparrow/go/schema"
)

// Def is one interface: its name, its version, who implements it, and the
// definitions that build it.
type Def struct {
	// Name is the interface's name, such as rookery.host.
	Name string
	// Version is its semantic version. The major version is part of its
	// identity (core 10.3).
	Version string
	// Implementers says which facets implement it, such as host.<id>.
	Implementers string
	// Summary is a short paragraph on what it covers, for its reference
	// page. Interface documents carry no annotations of their own.
	Summary string
	// Internal marks an interface between parts of Rookery (defineInternal).
	Internal bool

	define func(*idl.Builder)
	once   sync.Once
	iface  *schema.Interface
	hash   []byte
	err    error
}

// ID is the name with its major version, such as rookery.host@1.
func (d *Def) ID() string { return d.Name + "@" + schema.Major(d.Version) }

func (d *Def) build() {
	d.once.Do(func() {
		b := idl.New(d.Name, d.Version)
		d.define(b)
		d.iface, d.err = b.Build()
		if d.err == nil {
			d.hash, d.err = d.iface.Hash()
		}
	})
}

// Interface returns a copy of the interface document. It panics if the
// definitions are invalid, which the tests rule out.
func (d *Def) Interface() *schema.Interface {
	d.build()
	if d.err != nil {
		panic(d.err)
	}
	return d.iface.Clone()
}

// Hash returns the interface hash, the value of a facet's implements.
func (d *Def) Hash() []byte {
	d.build()
	if d.err != nil {
		panic(d.err)
	}
	return append([]byte{}, d.hash...)
}

// Err reports whether the definitions are valid.
func (d *Def) Err() error {
	d.build()
	return d.err
}

var registry, internal []*Def

func define(name, version, implementers, summary string, f func(*idl.Builder)) *Def {
	d := &Def{Name: name, Version: version, Implementers: implementers, Summary: summary, define: f}
	registry = append(registry, d)
	return d
}

// defineInternal defines an interface between parts of Rookery that ship
// together, such as rookery serve and its extension host. It has no
// vectors or reference page, and may change in any release.
func defineInternal(name, version, implementers, summary string, f func(*idl.Builder)) *Def {
	d := &Def{Name: name, Version: version, Implementers: implementers, Summary: summary, define: f, Internal: true}
	internal = append(internal, d)
	return d
}

// All returns every published interface, in the order of the reference.
func All() []*Def { return append([]*Def{}, registry...) }

// Internal returns the internal interfaces.
func Internal() []*Def { return append([]*Def{}, internal...) }

// Lookup finds an interface by name or by name@major.
func Lookup(name string) (*Def, error) {
	for _, d := range append(All(), internal...) {
		if d.Name == name || d.ID() == name {
			return d, nil
		}
	}
	return nil, fmt.Errorf("interfaces: no interface %q", name)
}

// MethodID returns the ID of a method of an interface, named
// "Service.method".
func MethodID(iface *schema.Interface, name string) (uint64, error) {
	svc, m, ok := strings.Cut(name, ".")
	if !ok {
		return 0, fmt.Errorf("interfaces: method name %q is not Service.method", name)
	}
	for _, s := range iface.Services {
		if s.Name != svc {
			continue
		}
		for _, mm := range s.Methods {
			if mm.Name == m {
				return mm.ID, nil
			}
		}
	}
	return 0, fmt.Errorf("interfaces: %s has no method %s", iface.Name, name)
}

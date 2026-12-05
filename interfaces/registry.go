// Package interfaces holds Magpie's Sparrow interface documents: the
// contracts of the host controller, of provisioners, of the domain facets
// of node magpie, and of the platform. Each file defines one interface
// with package idl, on top of Sparrow's schema package.
//
// Everything else is generated from these definitions: the canonical
// encodings, hashes and test vectors in vectors/, and the reference in
// docs/ (go run ./cmd/gen).
package interfaces

import (
	"sync"

	"github.com/aiviarium/magpie/interfaces/idl"
	"github.com/aiviarium/sparrow/go/schema"
)

// Def is one interface: its name, its version, who implements it, and the
// definitions that build it.
type Def struct {
	// Name is the interface's name, such as magpie.data.
	Name string
	// Version is its semantic version. The major version is part of its
	// identity (core 10.3).
	Version string
	// Implementers says which facets implement it, such as host.<id>.
	Implementers string
	// Summary is a short paragraph on what it covers, for its reference
	// page. Interface documents carry no annotations of their own.
	Summary string
	// Internal marks an interface between parts of Magpie (defineInternal).
	Internal bool

	define  func(*idl.Builder)
	once    sync.Once
	iface   *schema.Interface
	retired []schema.Retired
	hash    []byte
	err     error
}

// ID is the name with its major version, such as magpie.data@1.
func (d *Def) ID() string { return d.Name + "@" + schema.Major(d.Version) }

func (d *Def) build() {
	d.once.Do(func() {
		b := idl.New(d.Name, d.Version)
		d.define(b)
		d.iface, d.err = b.Build()
		d.retired = b.Retired()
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

// Retired are the IDs the interface no longer defines (idl.Builder.Retire),
// which a facet implementing it lists in its retired.
func (d *Def) Retired() []schema.Retired {
	d.build()
	return append([]schema.Retired{}, d.retired...)
}

// Err reports whether the definitions are valid.
func (d *Def) Err() error {
	d.build()
	return d.err
}

// registry is the published interfaces; internal, the interfaces between
// parts that ship together, which have no vectors or reference page.
var registry, internal []*Def

func define(name, version, implementers, summary string, f func(*idl.Builder)) *Def {
	d := &Def{Name: name, Version: version, Implementers: implementers, Summary: summary, define: f}
	registry = append(registry, d)
	return d
}

func defineInternal(name, version, implementers, summary string, f func(*idl.Builder)) *Def {
	d := &Def{Name: name, Version: version, Implementers: implementers, Summary: summary, define: f, Internal: true}
	internal = append(internal, d)
	return d
}

// Docs returns the interface documents of defs, which a node brings to
// the hub for the facets it publishes.
func Docs(defs ...*Def) []*schema.Interface {
	out := make([]*schema.Interface, len(defs))
	for i, d := range defs {
		out[i] = d.Interface()
	}
	return out
}

// Foreign wraps an interface another project defines, such as Sparrow's
// sparrow.directory, so a facet can implement it with conform. It is not
// one of All: its vectors and reference are its own project's.
func Foreign(iface *schema.Interface, implementers, summary string) *Def {
	d := &Def{Name: iface.Name, Version: iface.Version, Implementers: implementers, Summary: summary}
	d.once.Do(func() {
		d.iface = iface.Clone()
		d.hash, d.err = d.iface.Hash()
	})
	return d
}

// All returns every published interface, in the order of the reference.
func All() []*Def { return append([]*Def{}, registry...) }

// Internal returns the internal interfaces.
func Internal() []*Def { return append([]*Def{}, internal...) }

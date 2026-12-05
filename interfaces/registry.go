// Package interfaces holds Magpie's Sparrow interface documents: the
// contracts of the host controller, of provisioners, of the domain facets
// of node magpie, and of the platform. Each interface is written in
// Heron, in heron/<name>/index.heron, and heron/generate.sh writes its
// canonical document to documents/, which this package embeds.
//
// Everything else is generated from the documents: the hashes and test
// vectors in vectors/, the reference in docs/ and the TypeScript types
// (go run ./cmd/gen).
package interfaces

import (
	"embed"
	"fmt"
	"sort"
	"sync"

	"github.com/aiviarium/sparrow/go/schema"
)

// Annotation keys the interfaces carry.
const (
	// DocKey holds a one-line description of a type, field, variant,
	// service, method or sigil: the Heron doc comment (doc_key = "doc").
	DocKey = "doc"
	// LevelKey is the access hint of core 10.4: "use" or "manage".
	LevelKey = "sparrow.level"
	// ErrorsKey lists the core status codes a method returns on purpose,
	// by name, such as ["not_found", "failed_precondition"].
	ErrorsKey = "magpie.errors"
)

//go:embed documents/*.sparrow
var documents embed.FS

// Def is one interface: its name, its version, who implements it, and its
// document.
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
		b, err := documents.ReadFile("documents/" + d.Name + ".sparrow")
		if err != nil {
			d.err = fmt.Errorf("%s has no document: run heron/generate.sh", d.Name)
			return
		}
		if d.iface, d.err = schema.DecodeInterface(b); d.err != nil {
			return
		}
		if d.iface.Name != d.Name || d.iface.Version != d.Version {
			d.err = fmt.Errorf("documents/%s.sparrow is %s %s, not version %s", d.Name, d.iface.Name, d.iface.Version, d.Version)
			return
		}
		if d.err = d.iface.Validate(); d.err == nil {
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

// Retired are the IDs the interface no longer defines, which a facet
// implementing it lists in its retired. An interface document holds no
// retired ids, so they are kept here.
func (d *Def) Retired() []schema.Retired {
	out := append([]schema.Retired{}, d.retired...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Space != out[j].Space {
			return out[i].Space < out[j].Space
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// retire records the ids from to to of space as retired.
func (d *Def) retire(space schema.Space, from, to uint64) *Def {
	for id := from; id <= to; id++ {
		d.retired = append(d.retired, schema.Retired{Space: space, ID: id})
	}
	return d
}

// Err reports whether the definitions are valid.
func (d *Def) Err() error {
	d.build()
	return d.err
}

var registry, internal []*Def

func define(name, version, implementers, summary string) *Def {
	d := &Def{Name: name, Version: version, Implementers: implementers, Summary: summary}
	registry = append(registry, d)
	return d
}

// defineInternal defines an interface between parts of Magpie that ship
// together, such as the server and its local command line. It has no
// vectors or reference page, and may change in any release.
func defineInternal(name, version, implementers, summary string) *Def {
	d := &Def{Name: name, Version: version, Implementers: implementers, Summary: summary, Internal: true}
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

// TypeErrorDetail is the core library's ErrorDetail, the typed details of
// an error, which travel in Error.details as the dynamic value [82, detail].
const TypeErrorDetail uint64 = 82

// ErrorDetailTypes returns the core library's ErrorDetail and every type
// and sigil it reaches, as the interfaces that carry it define them. Error
// details travel as dynamic [82, detail] in Error messages, which interface
// closure does not count, so an interface only carries them where a method
// also carries them as data. A facet adds them so its peers can decode the
// details of its errors.
func ErrorDetailTypes() ([]schema.TypeDef, []schema.Sigil) {
	for _, d := range All() {
		i := d.Interface()
		types := map[uint64]*schema.TypeDef{}
		for k := range i.Types {
			types[i.Types[k].ID] = &i.Types[k]
		}
		sigils := map[uint64]schema.Sigil{}
		for _, s := range i.Sigils {
			sigils[s.ID] = s
		}
		if types[TypeErrorDetail] == nil {
			continue
		}
		seen := map[uint64]bool{}
		var ts []schema.TypeDef
		var ss []schema.Sigil
		var walk func(r schema.TypeRef)
		walk = func(r schema.TypeRef) {
			if r.Key != nil {
				walk(*r.Key)
			}
			if r.Elem != nil {
				walk(*r.Elem)
			}
			if r.Kind != schema.RefNamed || seen[r.ID] {
				return
			}
			t := types[r.ID]
			if t == nil {
				return
			}
			seen[r.ID] = true
			ts = append(ts, *t)
			for _, v := range t.Values {
				ss = append(ss, sigils[v])
			}
			walk(t.Target)
			for _, f := range t.Fields {
				walk(f.Type)
			}
		}
		walk(schema.Named(TypeErrorDetail))
		sort.Slice(ts, func(a, b int) bool { return ts[a].ID < ts[b].ID })
		sort.Slice(ss, func(a, b int) bool { return ss[a].ID < ss[b].ID })
		return ts, ss
	}
	panic("no interface carries ErrorDetail")
}

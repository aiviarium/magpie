// Package idl is a small definition layer on top of Sparrow's schema
// package. It builds interface documents (core 6.5) with fixed IDs,
// documentation annotations, access levels and the errors each method
// uses, and checks them with schema.Interface.Validate.
//
// IDs are always given explicitly, never assigned from the order of
// declarations, so moving code around cannot change the wire. The ranges:
//
//	types   64-127  the core library (core.go), the same in every interface
//	        128-511 the interface's own types
//	        512-    further libraries shared by a few interfaces
//	sigils  the same ranges
//
// Library definitions are left out of an interface when none of its
// services reach them, so an interface carries exactly what it uses, as
// core 6.5 requires. An unreached definition of the interface itself is an
// error, since it is most likely a mistake.
package idl

import (
	"fmt"
	"sort"
	"strings"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/status"
)

// Annotation keys written into the interfaces.
const (
	// DocKey holds a one-line description of a type, field, variant,
	// service, method or sigil. Sparrow defines no documentation key, so
	// this is Rookery's convention.
	DocKey = "doc"
	// LevelKey is the access hint of core 10.4: "use" or "manage".
	LevelKey = "sparrow.level"
	// ErrorsKey lists the core status codes a method returns on purpose,
	// by name, such as ["not_found", "failed_precondition"].
	ErrorsKey = "rookery.errors"
)

// Ref is a type reference.
type Ref = schema.TypeRef

// Built-in types (core 6.3).
var (
	Unit    = schema.Named(schema.TypeUnit)
	Bool    = schema.Named(schema.TypeBool)
	Int     = schema.Named(schema.TypeInt)
	Uint    = schema.Named(schema.TypeUint)
	Float   = schema.Named(schema.TypeFloat64)
	String  = schema.Named(schema.TypeString)
	Bytes   = schema.Named(schema.TypeBytes)
	Time    = schema.Named(schema.TypeTimestamp)
	UUID    = schema.Named(schema.TypeUUID)
	Dynamic = schema.Named(schema.TypeDynamic)
)

// List returns list<t>.
func List(t Ref) Ref { return schema.List(t) }

// Map returns map<k, v>.
func Map(k, v Ref) Ref { return schema.MapOf(k, v) }

// Stream returns stream<t>, only for a method's whole input or output.
func Stream(t Ref) Ref { return schema.Stream(t) }

// ByteStream returns a byte stream (core 7.8).
func ByteStream() Ref { return schema.ByteStream() }

// Named returns a reference to a type ID.
func Named(id uint64) Ref { return schema.Named(id) }

// Field is a struct field or a union variant. Tags are given in order of
// declaration, from 0.
type Field struct {
	name  string
	typ   Ref
	flags uint64
	doc   string
}

// F is a required field.
func F(name string, t Ref, doc string) Field { return Field{name: name, typ: t, doc: doc} }

// O is an optional field (flag 0x1).
func O(name string, t Ref, doc string) Field {
	return Field{name: name, typ: t, flags: schema.FieldOptional, doc: doc}
}

// Gone is a field that was optional and is removed: a tombstone (flag
// 0x4), which keeps its tag and type for good (core 6.7). Its doc says
// what it was.
func Gone(name string, t Ref, doc string) Field {
	return Field{name: name, typ: t, flags: schema.FieldOptional | schema.FieldRemoved, doc: doc}
}

// V is a union variant.
func V(name string, t Ref, doc string) Field { return Field{name: name, typ: t, doc: doc} }

// Value is one value of an enum, with its sigil.
type Value struct {
	Sigil uint64
	Name  string
	Doc   string
}

// E is an enum value.
func E(sigil uint64, name, doc string) Value { return Value{Sigil: sigil, Name: name, Doc: doc} }

// Level is the access hint of a method.
type Level string

// The two levels Sparrow knows (core 10.4).
const (
	Use    Level = "use"
	Manage Level = "manage"
)

// MethodOption changes a method.
type MethodOption func(*method)

type method struct {
	m      schema.Method
	level  Level
	errors []status.Code
}

// Idempotent sets the hint flag 0x1: calling it twice has the effect of
// calling it once.
func Idempotent() MethodOption {
	return func(m *method) { m.m.Flags |= schema.MethodIdempotent }
}

// Notification sets the flag 0x2: the caller expects no answer, and the
// output is unit.
func Notification() MethodOption {
	return func(m *method) { m.m.Flags |= schema.MethodNotification }
}

// Managed gives the method the level "manage". The default is "use".
func Managed() MethodOption { return func(m *method) { m.level = Manage } }

// Errors lists the core status codes the method returns on purpose. Codes
// every method may return, such as unavailable or internal, are not listed.
func Errors(codes ...status.Code) MethodOption {
	return func(m *method) { m.errors = append(m.errors, codes...) }
}

// Builder builds one interface document.
type Builder struct {
	name, version string
	types         map[uint64]*schema.TypeDef
	sigils        map[uint64]*schema.Sigil
	services      []*Service
	lib           map[uint64]bool // library types, pruned when unreached
	libSigils     map[uint64]bool
	inLib         bool
	typeNames     map[string]uint64
	retired       []schema.Retired
	errs          []string
}

// New starts an interface with the core library (core.go) in it.
func New(name, version string) *Builder {
	b := &Builder{
		name: name, version: version,
		types: map[uint64]*schema.TypeDef{}, sigils: map[uint64]*schema.Sigil{},
		lib: map[uint64]bool{}, libSigils: map[uint64]bool{}, typeNames: map[string]uint64{},
	}
	b.Library(func() { core(b) })
	return b
}

// Library runs define with every definition it makes marked as a library
// definition: one the interface carries only if a service reaches it.
func (b *Builder) Library(define func()) {
	was := b.inLib
	b.inLib = true
	define()
	b.inLib = was
}

func (b *Builder) failf(f string, args ...any) {
	b.errs = append(b.errs, fmt.Sprintf(f, args...))
}

func ann(doc string) schema.Annotations {
	a := schema.Annotations{}
	if doc != "" {
		a[DocKey] = cbor.AppendText(nil, doc)
	}
	return a
}

func (b *Builder) addType(t schema.TypeDef, doc string) Ref {
	if doc == "" {
		b.failf("type %s has no description", t.Name)
	}
	if _, dup := b.types[t.ID]; dup {
		b.failf("type ID %d is defined twice (%s and %s)", t.ID, b.types[t.ID].Name, t.Name)
	}
	if prev, dup := b.typeNames[t.Name]; dup {
		b.failf("type name %s is used twice (IDs %d and %d)", t.Name, prev, t.ID)
	}
	if !b.inLib && (t.ID < 128 || t.ID >= 512) {
		b.failf("type %s: an interface's own types use IDs 128-511, not %d", t.Name, t.ID)
	}
	t.Annotations = ann(doc)
	b.types[t.ID] = &t
	b.typeNames[t.Name] = t.ID
	if b.inLib {
		b.lib[t.ID] = true
	}
	return schema.Named(t.ID)
}

func (b *Builder) fields(owner string, fs []Field) []schema.Field {
	out := make([]schema.Field, len(fs))
	seen := map[string]bool{}
	for i, f := range fs {
		if seen[f.name] {
			b.failf("%s: field %s is declared twice", owner, f.name)
		}
		seen[f.name] = true
		out[i] = schema.Field{Tag: uint64(i), Name: f.name, Type: f.typ, Flags: f.flags, Annotations: ann(f.doc)}
	}
	return out
}

// Struct defines a struct.
func (b *Builder) Struct(id uint64, name, doc string, fields ...Field) Ref {
	return b.addType(schema.TypeDef{Kind: schema.KindStruct, ID: id, Name: name, Fields: b.fields(name, fields)}, doc)
}

// Sparse defines a sparse struct, encoded as a map from tag to value, for a
// type with many optional fields that are usually empty.
func (b *Builder) Sparse(id uint64, name, doc string, fields ...Field) Ref {
	for _, f := range fields {
		if f.flags&schema.FieldOptional == 0 {
			b.failf("sparse struct %s: field %s should be optional", name, f.name)
		}
	}
	return b.addType(schema.TypeDef{Kind: schema.KindStruct, ID: id, Name: name, Fields: b.fields(name, fields), Flags: schema.StructSparse}, doc)
}

// Union defines a union. Readers must handle variants they don't know, so
// a union can grow.
func (b *Builder) Union(id uint64, name, doc string, variants ...Field) Ref {
	for _, v := range variants {
		if v.flags&schema.FieldOptional != 0 && v.flags&schema.FieldRemoved == 0 {
			b.failf("union %s: variant %s cannot be optional", name, v.name)
		}
	}
	return b.addType(schema.TypeDef{Kind: schema.KindUnion, ID: id, Name: name, Fields: b.fields(name, variants)}, doc)
}

// Alias defines a named alias: a typed wrapper with its target's encoding.
func (b *Builder) Alias(id uint64, name, doc string, target Ref) Ref {
	return b.addType(schema.TypeDef{Kind: schema.KindAlias, ID: id, Name: name, Target: target}, doc)
}

// Enum defines an enum and the sigils of its values, each named
// "<enum>.<value>" (core 6.5).
func (b *Builder) Enum(id uint64, name, doc string, values ...Value) Ref {
	ids := make([]uint64, len(values))
	for i, v := range values {
		if _, dup := b.sigils[v.Sigil]; dup {
			b.failf("enum %s: sigil %d is defined twice", name, v.Sigil)
		}
		if !b.inLib && (v.Sigil < 128 || v.Sigil >= 512) {
			b.failf("enum %s: an interface's own sigils use 128-511, not %d", name, v.Sigil)
		}
		b.sigils[v.Sigil] = &schema.Sigil{ID: v.Sigil, Name: name + "." + v.Name, Kind: schema.SigilEnumValue, Annotations: ann(v.Doc)}
		if b.inLib {
			b.libSigils[v.Sigil] = true
		}
		ids[i] = v.Sigil
	}
	return b.addType(schema.TypeDef{Kind: schema.KindEnum, ID: id, Name: name, Values: ids}, doc)
}

// Service is a service being defined.
type Service struct {
	b       *Builder
	id      uint64
	name    string
	doc     string
	methods []*method
}

// Service starts a service.
func (b *Builder) Service(id uint64, name, doc string) *Service {
	if doc == "" {
		b.failf("service %s has no description", name)
	}
	for _, s := range b.services {
		if s.id == id || s.name == name {
			b.failf("service %d %s is defined twice", id, name)
		}
	}
	s := &Service{b: b, id: id, name: name, doc: doc}
	b.services = append(b.services, s)
	return s
}

// Method adds a method. Its description is one line, and says what the
// method does for the caller.
func (s *Service) Method(id uint64, name string, in, out Ref, doc string, opts ...MethodOption) *Service {
	if doc == "" {
		s.b.failf("method %s.%s has no description", s.name, name)
	}
	m := &method{m: schema.Method{ID: id, Name: name, Input: in, Output: out, Errors: []uint64{}}, level: Use}
	for _, o := range opts {
		o(m)
	}
	m.m.Annotations = ann(doc)
	for _, svc := range s.b.services {
		for _, o := range svc.methods {
			if o.m.ID == id {
				s.b.failf("method ID %d is used by %s and %s.%s", id, o.m.Name, s.name, name)
			}
			if svc == s && o.m.Name == name {
				s.b.failf("method %s.%s is defined twice", s.name, name)
			}
		}
	}
	s.methods = append(s.methods, m)
	return s
}

// The spaces an ID belongs to, for Retire.
const (
	SpaceType    = schema.SpaceType
	SpaceService = schema.SpaceService
	SpaceMethod  = schema.SpaceMethod
	SpaceSigil   = schema.SpaceSigil
)

// Retire records IDs the interface defined once and no longer does, such
// as a method taken out: they are never used again. An interface document
// has no place for them (core 6.5), so they live beside it, and the
// generator counts them when it checks that a change is compatible, as
// core 6.7 counts a facet's retired IDs.
func (b *Builder) Retire(space schema.Space, ids ...uint64) {
	for _, id := range ids {
		b.retired = append(b.retired, schema.Retired{Space: space, ID: id})
	}
}

// Retired are the IDs Retire recorded, sorted.
func (b *Builder) Retired() []schema.Retired {
	out := append([]schema.Retired{}, b.retired...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Space != out[j].Space {
			return out[i].Space < out[j].Space
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Build checks the definitions and returns the interface document.
func (b *Builder) Build() (*schema.Interface, error) {
	for _, r := range b.retired {
		used := false
		switch r.Space {
		case schema.SpaceType:
			_, used = b.types[r.ID]
		case schema.SpaceSigil:
			_, used = b.sigils[r.ID]
		case schema.SpaceService, schema.SpaceMethod:
			for _, s := range b.services {
				used = used || r.Space == schema.SpaceService && s.id == r.ID
				for _, m := range s.methods {
					used = used || r.Space == schema.SpaceMethod && m.m.ID == r.ID
				}
			}
		}
		if used {
			b.failf("retired ID %d of space %d is defined", r.ID, r.Space)
		}
	}
	if len(b.errs) > 0 {
		return nil, fmt.Errorf("%s: %s", b.name, strings.Join(b.errs, "; "))
	}
	types := map[uint64]*schema.TypeDef{}
	for id, t := range b.types {
		types[id] = t
	}
	var roots []Ref
	for _, s := range b.services {
		for _, m := range s.methods {
			roots = append(roots, m.m.Input, m.m.Output)
		}
	}
	seenT, seenS := reach(types, roots)
	iface := &schema.Interface{Name: b.name, Version: b.version, Types: []schema.TypeDef{}, Services: []schema.Service{}, Sigils: []schema.Sigil{}}
	var problems []string
	for _, id := range sortedKeys(types) {
		if !seenT[id] {
			if !b.lib[id] {
				problems = append(problems, fmt.Sprintf("type %d %s is not reached from any method", id, types[id].Name))
			}
			continue
		}
		iface.Types = append(iface.Types, *types[id])
	}
	for _, id := range sortedKeys(b.sigils) {
		if !seenS[id] {
			if !b.libSigils[id] {
				problems = append(problems, fmt.Sprintf("sigil %d %s is not reached", id, b.sigils[id].Name))
			}
			continue
		}
		iface.Sigils = append(iface.Sigils, *b.sigils[id])
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%s: %s", b.name, strings.Join(problems, "; "))
	}
	for _, s := range b.services {
		svc := schema.Service{ID: s.id, Name: s.name, Methods: []schema.Method{}, Annotations: ann(s.doc)}
		for _, m := range s.methods {
			mm := m.m
			if schema.NeedsEnd(mm.Input, types) {
				mm.Flags |= schema.MethodInputEnd
			}
			if schema.NeedsEnd(mm.Output, types) {
				mm.Flags |= schema.MethodOutputEnd
			}
			mm.Annotations[LevelKey] = cbor.AppendText(nil, string(m.level))
			if len(m.errors) > 0 {
				codes := append([]status.Code{}, m.errors...)
				sort.Slice(codes, func(i, j int) bool { return codes[i] < codes[j] })
				enc := cbor.AppendArrayHead(nil, len(codes))
				for i, c := range codes {
					if c == status.OK || c > status.Unauthenticated {
						return nil, fmt.Errorf("%s: method %s.%s lists %v, which is not an application status", b.name, s.name, mm.Name, c.Name())
					}
					if i > 0 && codes[i-1] == c {
						return nil, fmt.Errorf("%s: method %s.%s lists %v twice", b.name, s.name, mm.Name, c.Name())
					}
					enc = cbor.AppendText(enc, c.Name())
				}
				mm.Annotations[ErrorsKey] = enc
			}
			svc.Methods = append(svc.Methods, mm)
		}
		iface.Services = append(iface.Services, svc)
	}
	c := iface.Canonical()
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", b.name, err)
	}
	return c, nil
}

func sortedKeys[V any](m map[uint64]V) []uint64 {
	out := make([]uint64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Opt returns optional<t>, for a method's whole input or output that may be
// absent. Fields use O instead.
func Opt(t Ref) Ref { return schema.Optional(t) }

// reach returns the types and sigils reached from some references, as core
// 6.5 counts reachability.
func reach(types map[uint64]*schema.TypeDef, roots []Ref) (map[uint64]bool, map[uint64]bool) {
	seenT, seenS := map[uint64]bool{}, map[uint64]bool{}
	var walk func(r Ref)
	walk = func(r Ref) {
		switch r.Kind {
		case schema.RefMap:
			walk(*r.Key)
			walk(*r.Elem)
			return
		case schema.RefList, schema.RefOptional, schema.RefStream:
			walk(*r.Elem)
			return
		case schema.RefByteStream:
			return
		}
		t := types[r.ID]
		if t == nil || seenT[r.ID] {
			return
		}
		seenT[r.ID] = true
		switch t.Kind {
		case schema.KindStruct, schema.KindUnion:
			for _, f := range t.Fields {
				if !f.Removed() {
					walk(f.Type)
				}
			}
		case schema.KindEnum:
			for _, v := range t.Values {
				seenS[v] = true
			}
		case schema.KindAlias:
			walk(t.Target)
		}
	}
	for _, r := range roots {
		walk(r)
	}
	return seenT, seenS
}

// ErrorDetailTypes returns the core library's ErrorDetail and every type
// and sigil it reaches. Error details travel as dynamic [82, detail] in
// Error messages, which interface closure does not count, so an interface
// only carries them where a method also carries them as data. A facet adds
// them so its peers can decode the details of its errors.
func ErrorDetailTypes() ([]schema.TypeDef, []schema.Sigil) {
	b := New("", "")
	seenT, seenS := reach(b.types, []Ref{ErrorDetail})
	var ts []schema.TypeDef
	for _, id := range sortedKeys(b.types) {
		if seenT[id] {
			ts = append(ts, *b.types[id])
		}
	}
	var ss []schema.Sigil
	for _, id := range sortedKeys(b.sigils) {
		if seenS[id] {
			ss = append(ss, *b.sigils[id])
		}
	}
	return ts, ss
}

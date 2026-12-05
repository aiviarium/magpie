// Package sval builds and reads Sparrow values by the names an interface
// gives its fields and enum values, so handlers and clients don't carry
// field tags or sigil numbers around. The value package works by tag;
// this maps names to tags through the facet's definition.
package sval

import (
	"fmt"
	"strings"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"
)

// Types indexes a facet's types and sigils by name.
type Types struct {
	f      *schema.Facet
	types  map[string]*schema.TypeDef
	sigils map[string]uint64
	names  map[uint64]string
}

// New indexes f.
func New(f *schema.Facet) *Types {
	t := &Types{f: f, types: map[string]*schema.TypeDef{}, sigils: map[string]uint64{}, names: map[uint64]string{}}
	for i := range f.Types {
		t.types[f.Types[i].Name] = &f.Types[i]
	}
	for _, s := range f.Sigils {
		t.sigils[s.Name] = s.ID
		t.names[s.ID] = s.Name
	}
	return t
}

// Facet is the indexed facet.
func (t *Types) Facet() *schema.Facet { return t.f }

// Struct builds a value of struct type typ from field names. Nil values
// are left out, which is how an optional field is absent.
func (t *Types) Struct(typ string, fields map[string]any) (value.Struct, error) {
	td := t.types[typ]
	if td == nil || td.Kind != schema.KindStruct {
		return nil, fmt.Errorf("sval: %s has no struct %s", t.f.Name, typ)
	}
	out := value.Struct{}
	for name, v := range fields {
		f := field(td, name)
		if f == nil {
			return nil, fmt.Errorf("sval: struct %s has no field %s", typ, name)
		}
		if v == nil {
			continue
		}
		out[f.Tag] = v
	}
	return out, nil
}

// MustStruct is Struct for values a program builds itself.
func (t *Types) MustStruct(typ string, fields map[string]any) value.Struct {
	s, err := t.Struct(typ, fields)
	if err != nil {
		panic(err)
	}
	return s
}

// Fields reads a struct value of type typ by field names. Fields this
// side does not know are dropped.
func (t *Types) Fields(typ string, v any) (map[string]any, error) {
	td := t.types[typ]
	if td == nil || td.Kind != schema.KindStruct {
		return nil, fmt.Errorf("sval: %s has no struct %s", t.f.Name, typ)
	}
	s, ok := v.(value.Struct)
	if !ok {
		if v == nil {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("sval: a %s is a struct, not %T", typ, v)
	}
	out := map[string]any{}
	for tag, x := range s {
		if f := td.Field(tag); f != nil && !f.Removed() {
			out[f.Name] = x
		}
	}
	return out, nil
}

// Enum returns the sigil of an enum value, by "Type.value".
func (t *Types) Enum(name string) uint64 {
	id, ok := t.sigils[name]
	if !ok {
		panic(fmt.Sprintf("sval: %s has no sigil %s", t.f.Name, name))
	}
	return id
}

// Sigil is Enum that reports a missing sigil instead of panicking.
func (t *Types) Sigil(name string) (uint64, bool) {
	id, ok := t.sigils[name]
	return id, ok
}

// EnumName returns the value name of a sigil ("online" for
// HostState.online), or "" for a sigil this side does not know.
func (t *Types) EnumName(v any) string {
	id, ok := v.(uint64)
	if !ok {
		return ""
	}
	n := t.names[id]
	if i := strings.LastIndexByte(n, '.'); i >= 0 {
		return n[i+1:]
	}
	return n
}

func field(td *schema.TypeDef, name string) *schema.Field {
	for i := range td.Fields {
		if td.Fields[i].Name == name && !td.Fields[i].Removed() {
			return &td.Fields[i]
		}
	}
	return nil
}

// String returns a string field, or "".
func String(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// Uint returns a uint field, or 0.
func Uint(m map[string]any, k string) uint64 { u, _ := m[k].(uint64); return u }

// List returns a list field, or nil.
func List(m map[string]any, k string) []any { l, _ := m[k].([]any); return l }

// Codec returns the facet's value codec.
func (t *Types) Codec() (*value.Codec, error) { return value.New(t.f) }

// Error returns a call error with a typed ErrorDetail (core type 82): the
// variant by name, such as "missing", and its value by field names.
func (t *Types) Error(code status.Code, message, variant, detailType string, fields map[string]any) error {
	e := &session.Error{Code: code, Message: message}
	td := t.types["ErrorDetail"]
	if td == nil {
		return e
	}
	f := field(td, variant)
	if f == nil {
		return e
	}
	v, err := t.Struct(detailType, fields)
	if err != nil {
		return e
	}
	c, err := value.New(t.f)
	if err != nil {
		return e
	}
	raw, err := c.Encode(schema.Named(schema.TypeDynamic), value.Dynamic{Type: td.ID, Value: value.Union{Tag: f.Tag, Value: v}})
	if err == nil {
		e.Details = raw
	}
	return e
}

// NotFound is a not_found error with a Missing detail.
func (t *Types) NotFound(kind, id string) error {
	return t.Error(status.NotFound, fmt.Sprintf("no %s %s", kind, id), "missing", "Missing", map[string]any{"kind": kind, "id": id})
}

// Invalid is an invalid_argument error with one Problem.
func (t *Types) Invalid(path []string, message string) error {
	e := &session.Error{Code: status.InvalidArgument, Message: message}
	td := t.types["ErrorDetail"]
	if td == nil {
		return e
	}
	f := field(td, "problems")
	p, err := t.Struct("Problem", map[string]any{"path": toAny(path), "message": message})
	c, cerr := value.New(t.f)
	if f == nil || err != nil || cerr != nil {
		return e
	}
	raw, err := c.Encode(schema.Named(schema.TypeDynamic), value.Dynamic{Type: td.ID, Value: value.Union{Tag: f.Tag, Value: []any{p}}})
	if err == nil {
		e.Details = raw
	}
	return e
}

// Union builds a value of union type typ by its variant's name.
func (t *Types) Union(typ, variant string, v any) (value.Union, error) {
	td := t.types[typ]
	if td == nil || td.Kind != schema.KindUnion {
		return value.Union{}, fmt.Errorf("sval: %s has no union %s", t.f.Name, typ)
	}
	f := field(td, variant)
	if f == nil {
		return value.Union{}, fmt.Errorf("sval: union %s has no variant %s", typ, variant)
	}
	return value.Union{Tag: f.Tag, Value: v}, nil
}

// MustUnion is Union for values a program builds itself.
func (t *Types) MustUnion(typ, variant string, v any) value.Union {
	u, err := t.Union(typ, variant, v)
	if err != nil {
		panic(err)
	}
	return u
}

// Variant reads a union value of type typ: its variant's name ("" for
// one this side does not know) and its value.
func (t *Types) Variant(typ string, v any) (string, any) {
	td := t.types[typ]
	u, ok := v.(value.Union)
	if td == nil || !ok {
		return "", nil
	}
	if f := td.Field(u.Tag); f != nil && !f.Removed() {
		return f.Name, u.Value
	}
	return "", u.Value
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// StringMap reads a map of strings to strings, as the value package
// decodes it (cbor.Map) or as a program builds it (map[string]any).
func StringMap(v any) map[string]string {
	out := map[string]string{}
	switch m := v.(type) {
	case cbor.Map:
		for _, p := range m {
			k, ok1 := p.Key.(string)
			s, ok2 := p.Value.(string)
			if ok1 && ok2 {
				out[k] = s
			}
		}
	case map[string]any:
		for k, x := range m {
			if s, ok := x.(string); ok {
				out[k] = s
			}
		}
	}
	return out
}

// AnyMap reads a map with text keys, as the value package decodes it
// (cbor.Map) or as a program builds it (map[string]any).
func AnyMap(v any) map[string]any {
	out := map[string]any{}
	switch m := v.(type) {
	case cbor.Map:
		for _, p := range m {
			if k, ok := p.Key.(string); ok {
				out[k] = p.Value
			}
		}
	case map[string]any:
		for k, x := range m {
			out[k] = x
		}
	}
	return out
}

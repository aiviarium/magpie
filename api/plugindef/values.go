package plugindef

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/platform/api"
)

// TypeNamed finds a type of a facet document by name, or nil.
func TypeNamed(f *schema.Facet, name string) *schema.TypeDef {
	if f == nil {
		return nil
	}
	for i := range f.Types {
		if f.Types[i].Name == name {
			return &f.Types[i]
		}
	}
	return nil
}

// Struct is the struct of a facet document by name, or an error saying
// what is missing.
func Struct(f *schema.Facet, name string) (*schema.TypeDef, error) {
	td := TypeNamed(f, name)
	if td == nil || td.Kind != schema.KindStruct {
		return nil, fmt.Errorf("%s is not a struct of the definition's types: %w", name, api.ErrInvalid)
	}
	return td, nil
}

// ValueError is a value that does not fit its type, with where.
type ValueError struct {
	Path    []string
	Message string
}

func (e *ValueError) Error() string {
	if len(e.Path) == 0 {
		return e.Message
	}
	return strings.Join(e.Path, ".") + ": " + e.Message
}
func (e *ValueError) Unwrap() error { return api.ErrInvalid }

// CheckStruct checks plain values, by field name, against the struct
// name of a facet document: Sparrow's own validation of a value of the
// type, after the names are read as the fields' tags.
func CheckStruct(f *schema.Facet, name string, v map[string]any) error {
	td, err := Struct(f, name)
	if err != nil {
		return err
	}
	c, err := codecOf(f)
	if err != nil {
		return err
	}
	s, err := structIn(f, td, v, nil)
	if err != nil {
		return err
	}
	if _, err := c.Encode(schema.Named(td.ID), s); err != nil {
		var ve *value.Error
		if errors.As(err, &ve) {
			path := strings.Split(strings.TrimPrefix(ve.Path, "."), ".")
			if len(path) == 1 && path[0] == "" {
				path = nil
			}
			return &ValueError{Path: path, Message: ve.Msg}
		}
		return &ValueError{Message: err.Error()}
	}
	return nil
}

func codecOf(f *schema.Facet) (*value.Codec, error) {
	g := f.Clone()
	if g.ID == 0 {
		g.ID = schema.FirstFreeFacetID
	}
	return value.New(g)
}

func structIn(f *schema.Facet, td *schema.TypeDef, v map[string]any, path []string) (value.Struct, error) {
	out := value.Struct{}
	for k, x := range v {
		var fd *schema.Field
		for i := range td.Fields {
			if td.Fields[i].Name == k && !td.Fields[i].Removed() {
				fd = &td.Fields[i]
			}
		}
		p := append(append([]string(nil), path...), k)
		if fd == nil {
			return nil, &ValueError{Path: p, Message: fmt.Sprintf("%s has no field %s", td.Name, k)}
		}
		if x == nil {
			continue
		}
		y, err := valueIn(f, fd.Type, x, p)
		if err != nil {
			return nil, err
		}
		out[fd.Tag] = y
	}
	return out, nil
}

// valueIn reads a plain value (as JSON or a ValueMap gives it) as the
// Go representation package value encodes for t: structs by field tag,
// enums by sigil, integral floats as integers.
func valueIn(f *schema.Facet, t schema.TypeRef, v any, path []string) (any, error) {
	bad := func(what string) error {
		return &ValueError{Path: path, Message: fmt.Sprintf("is %s, not %T", what, v)}
	}
	switch t.Kind {
	case schema.RefOptional:
		return valueIn(f, *t.Elem, v, path)
	case schema.RefList:
		l, ok := v.([]any)
		if !ok {
			return nil, bad("a list")
		}
		out := make([]any, len(l))
		for i, e := range l {
			y, err := valueIn(f, *t.Elem, e, append(path, fmt.Sprint(i)))
			if err != nil {
				return nil, err
			}
			out[i] = y
		}
		return out, nil
	case schema.RefMap:
		m, ok := v.(map[string]any)
		if !ok {
			return nil, bad("a map")
		}
		out := cbor.Map{}
		for k, e := range m {
			y, err := valueIn(f, *t.Elem, e, append(path, k))
			if err != nil {
				return nil, err
			}
			out = append(out, cbor.Pair{Key: k, Value: y})
		}
		return out, nil
	case schema.RefNamed:
	default:
		return v, nil
	}
	switch t.ID {
	case schema.TypeInt, schema.TypeUint:
		if x, ok := v.(float64); ok {
			if x != math.Trunc(x) {
				return nil, bad("a whole number")
			}
			if t.ID == schema.TypeUint {
				if x < 0 {
					return nil, bad("a number of at least 0")
				}
				return uint64(x), nil
			}
			return int64(x), nil
		}
		return v, nil
	}
	if t.ID <= schema.MaxBuiltinType {
		return v, nil
	}
	for i := range f.Types {
		td := &f.Types[i]
		if td.ID != t.ID {
			continue
		}
		switch td.Kind {
		case schema.KindAlias:
			return valueIn(f, td.Target, v, path)
		case schema.KindStruct:
			m, ok := v.(map[string]any)
			if !ok {
				return nil, bad("a struct " + td.Name)
			}
			return structIn(f, td, m, path)
		case schema.KindEnum:
			s, ok := v.(string)
			if !ok {
				return v, nil
			}
			for _, sg := range f.Sigils {
				if sg.Name == s || strings.HasSuffix(sg.Name, "."+s) {
					for _, id := range td.Values {
						if id == sg.ID {
							return id, nil
						}
					}
				}
			}
			return nil, &ValueError{Path: path, Message: fmt.Sprintf("%q is not a value of %s", s, td.Name)}
		}
	}
	return v, nil
}

package gen

import (
	"time"

	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/value"
)

// sampler makes a small value of every type: required fields filled,
// optional fields left out, the first variant of a union, the first value
// of an enum, one element in lists and maps near the top. The values show
// the wire shape; they are not meaningful data.
type sampler struct {
	types map[uint64]*schema.TypeDef
}

var (
	sampleTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sampleUUID = value.UUID{0x01, 0x93, 0x00, 0x00, 0x00, 0x00, 0x70, 0x00, 0x80, 0x00, 0, 0, 0, 0, 0, 0x01}
)

func (s *sampler) ref(r schema.TypeRef, hint string, depth int) any {
	switch r.Kind {
	case schema.RefList:
		if depth > 3 {
			return []any{}
		}
		return []any{s.ref(*r.Elem, hint, depth+1)}
	case schema.RefMap:
		if depth > 3 {
			return map[string]any{}
		}
		k := s.ref(*r.Key, "key", depth+1)
		if ks, ok := k.(string); ok {
			return map[string]any{ks: s.ref(*r.Elem, hint, depth+1)}
		}
		return map[string]any{}
	case schema.RefOptional:
		return nil
	case schema.RefByteStream:
		return value.Token(1)
	}
	switch r.ID {
	case schema.TypeUnit:
		return nil
	case schema.TypeBool:
		return true
	case schema.TypeInt:
		return int64(-1)
	case schema.TypeUint:
		return uint64(1)
	case schema.TypeFloat32, schema.TypeFloat64:
		return 0.5
	case schema.TypeString:
		if hint == "" {
			hint = "text"
		}
		return hint
	case schema.TypeBytes:
		return []byte{0x01, 0x02}
	case schema.TypeTimestamp:
		return sampleTime
	case schema.TypeUUID:
		return sampleUUID
	case schema.TypeDynamic:
		return value.Dynamic{Type: schema.TypeString, Value: "dynamic"}
	}
	t := s.types[r.ID]
	if t == nil {
		return nil
	}
	switch t.Kind {
	case schema.KindAlias:
		return s.ref(t.Target, hint, depth)
	case schema.KindEnum:
		return t.Values[0]
	case schema.KindUnion:
		for _, f := range t.Fields {
			if !f.Removed() {
				return value.Union{Tag: f.Tag, Value: s.ref(f.Type, f.Name, depth+1)}
			}
		}
		return nil
	}
	st := value.Struct{}
	for _, f := range t.Fields {
		if f.Removed() || f.Optional() {
			continue
		}
		st[f.Tag] = s.ref(f.Type, f.Name, depth+1)
	}
	return st
}

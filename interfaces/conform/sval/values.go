package sval

// The core type Value (a union) and ValueMap, to and from plain Go
// values: nil, bool, int64, float64, string, []byte, time.Time,
// value.UUID, []any and map[string]any.

import (
	"fmt"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/status"
	"github.com/aiviarium/sparrow/go/value"
)

// ValueOut is v as the Value union of a facet that defines it. A kind it
// does not know goes out as its text.
func ValueOut(t *Types, v any) value.Union {
	u := func(variant string, x any) value.Union { return t.MustUnion("Value", variant, x) }
	switch x := v.(type) {
	case nil:
		return u("null", nil)
	case bool:
		return u("bool", x)
	case int:
		return u("int", int64(x))
	case int32:
		return u("int", int64(x))
	case int64:
		return u("int", x)
	case uint64:
		if x <= 1<<63-1 {
			return u("int", int64(x))
		}
		return u("float", float64(x))
	case float32:
		return u("float", float64(x))
	case float64:
		return u("float", x)
	case string:
		return u("text", x)
	case []byte:
		return u("bytes", x)
	case time.Time:
		return u("time", x)
	case value.UUID:
		return u("uuid", x)
	case [16]byte:
		return u("uuid", value.UUID(x))
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = ValueOut(t, e)
		}
		return u("list", l)
	case map[string]any:
		return u("map", ValuesOut(t, x))
	}
	return u("text", fmt.Sprint(v))
}

// ValuesOut is vs as a ValueMap.
func ValuesOut(t *Types, vs map[string]any) map[string]any {
	m := make(map[string]any, len(vs))
	for k, e := range vs {
		m[k] = ValueOut(t, e)
	}
	return m
}

// ValueIn reads a Value union.
func ValueIn(t *Types, v any) (any, error) {
	name, x := t.Variant("Value", v)
	switch name {
	case "null":
		return nil, nil
	case "bool", "text", "bytes":
		return x, nil
	case "int":
		return x.(int64), nil
	case "float":
		return x.(float64), nil
	case "time":
		tm, _ := x.(cbor.Time)
		return tm.Time().UTC(), nil
	case "uuid":
		id, _ := x.(value.UUID)
		return id, nil
	case "list":
		l, _ := x.([]any)
		out := make([]any, len(l))
		for i, e := range l {
			var err error
			if out[i], err = ValueIn(t, e); err != nil {
				return nil, err
			}
		}
		return out, nil
	case "map":
		return ValuesIn(t, x)
	}
	return nil, session.Errorf(status.InvalidArgument, "a value of a kind this side does not know")
}

// ValuesIn reads a ValueMap.
func ValuesIn(t *Types, v any) (map[string]any, error) {
	out := map[string]any{}
	var err error
	switch m := v.(type) {
	case cbor.Map:
		for _, p := range m {
			k, ok := p.Key.(string)
			if !ok {
				return nil, session.Errorf(status.InvalidArgument, "a value map's keys are strings")
			}
			if out[k], err = ValueIn(t, p.Value); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for k, x := range m {
			if out[k], err = ValueIn(t, x); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// Codec converts values to and from the Value union of one facet.
type Codec struct{ t *Types }

// NewCodec indexes f, which defines Value and ValueMap.
func NewCodec(f *schema.Facet) *Codec { return &Codec{t: New(f)} }

// Out is ValueOut.
func (c *Codec) Out(v any) value.Union { return ValueOut(c.t, v) }

// In is ValueIn.
func (c *Codec) In(v any) (any, error) { return ValueIn(c.t, v) }

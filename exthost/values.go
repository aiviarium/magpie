package exthost

import (
	"fmt"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/sval"
)

// ValueOut is an api.Value as the Value union of a facet that defines it,
// such as rookery.ext or a plugin's facet.
func ValueOut(t *sval.Types, v api.Value) value.Union {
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
	case api.UUID:
		return u("uuid", value.UUID(x))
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

// ValuesOut is a ValueMap.
func ValuesOut(t *sval.Types, vs api.Values) map[string]any {
	m := make(map[string]any, len(vs))
	for k, e := range vs {
		m[k] = ValueOut(t, e)
	}
	return m
}

// ValueIn reads a Value union.
func ValueIn(t *sval.Types, v any) (api.Value, error) {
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
		return api.UUID(id), nil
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
	return nil, fmt.Errorf("a value of a kind this side does not know")
}

// ValuesIn reads a ValueMap.
func ValuesIn(t *sval.Types, v any) (api.Values, error) {
	out := api.Values{}
	var err error
	switch m := v.(type) {
	case cbor.Map:
		for _, p := range m {
			k, ok := p.Key.(string)
			if !ok {
				return nil, fmt.Errorf("a value map's keys are strings")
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

// Codec converts api.Values to and from the Value union of one facet,
// for callers outside the platform.
type Codec struct{ t *sval.Types }

// NewCodec indexes f, which defines Value (type 79) and ValueMap.
func NewCodec(f *schema.Facet) *Codec { return &Codec{t: sval.New(f)} }

// Out is ValueOut.
func (c *Codec) Out(v api.Value) value.Union { return ValueOut(c.t, v) }

// In is ValueIn.
func (c *Codec) In(v any) (api.Value, error) { return ValueIn(c.t, v) }

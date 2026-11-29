// Package dyn keeps api.Value in JSON, losslessly, so Postgres can hold it
// in jsonb and still be queried: nil, bool, string, lists and maps are
// plain JSON; int64 is a JSON integer and float64 a number with a point or
// an exponent; bytes, times, UUIDs and floats JSON cannot spell are
// one-key objects ({"$b": base64}, {"$t": RFC 3339}, {"$u": hex},
// {"$f": "NaN"}). A map whose only key starts with $ is wrapped in
// {"$m": …} so it is never mistaken for one of those.
package dyn

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aiviarium/rookery/platform/api"
)

// Marshal encodes a value.
func Marshal(v api.Value) ([]byte, error) {
	var b bytes.Buffer
	if err := enc(&b, v, 0); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// MustMarshal is Marshal for values known to be valid; a bad one is nil.
func MustMarshal(v api.Value) []byte {
	b, err := Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return b
}

// MarshalValues encodes values by name; nil is {}.
func MarshalValues(m api.Values) ([]byte, error) {
	if m == nil {
		return []byte("{}"), nil
	}
	return Marshal(m)
}

const maxDepth = 64

func enc(b *bytes.Buffer, v any, depth int) error {
	if depth > maxDepth {
		return fmt.Errorf("dyn: a value nests deeper than %d: %w", maxDepth, api.ErrInvalid)
	}
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case int:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int32:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case uint64:
		if x > math.MaxInt64 {
			return fmt.Errorf("dyn: %d does not fit an int: %w", x, api.ErrInvalid)
		}
		b.WriteString(strconv.FormatUint(x, 10))
	case float32:
		return enc(b, float64(x), depth)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			b.WriteString(`{"$f":"` + strconv.FormatFloat(x, 'g', -1, 64) + `"}`)
			return nil
		}
		s := strconv.FormatFloat(x, 'g', -1, 64)
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		b.WriteString(s)
	case string:
		writeString(b, x)
	case []byte:
		b.WriteString(`{"$b":"` + base64.StdEncoding.EncodeToString(x) + `"}`)
	case time.Time:
		b.WriteString(`{"$t":"` + x.UTC().Format(time.RFC3339Nano) + `"}`)
	case api.UUID:
		b.WriteString(`{"$u":"` + hex.EncodeToString(x[:]) + `"}`)
	case [16]byte:
		return enc(b, api.UUID(x), depth)
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := enc(b, e, depth+1); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		wrap := len(keys) == 1 && strings.HasPrefix(keys[0], "$")
		if wrap {
			b.WriteString(`{"$m":`)
		}
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeString(b, k)
			b.WriteByte(':')
			if err := enc(b, x[k], depth+1); err != nil {
				return err
			}
		}
		b.WriteByte('}')
		if wrap {
			b.WriteByte('}')
		}
	default:
		return fmt.Errorf("dyn: %T is not a value: %w", v, api.ErrInvalid)
	}
	return nil
}

func writeString(b *bytes.Buffer, s string) {
	j, _ := json.Marshal(s)
	b.Write(j)
}

// Unmarshal decodes what Marshal wrote.
func Unmarshal(data []byte) (api.Value, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var raw any
	if err := d.Decode(&raw); err != nil {
		return nil, fmt.Errorf("dyn: %w", err)
	}
	return dec(raw)
}

// UnmarshalValues decodes values by name; null or empty is nil.
func UnmarshalValues(data []byte) (api.Values, error) {
	if len(data) == 0 {
		return nil, nil
	}
	v, err := Unmarshal(data)
	if err != nil || v == nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("dyn: values are a map, not %T", v)
	}
	return m, nil
}

func dec(v any) (any, error) {
	switch x := v.(type) {
	case nil, bool, string:
		return x, nil
	case json.Number:
		s := x.String()
		if strings.ContainsAny(s, ".eE") {
			return strconv.ParseFloat(s, 64)
		}
		return strconv.ParseInt(s, 10, 64)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			d, err := dec(e)
			if err != nil {
				return nil, err
			}
			out[i] = d
		}
		return out, nil
	case map[string]any:
		if len(x) == 1 {
			for k, e := range x {
				s, _ := e.(string)
				switch k {
				case "$b":
					return base64.StdEncoding.DecodeString(s)
				case "$t":
					return time.Parse(time.RFC3339Nano, s)
				case "$u":
					var u api.UUID
					h, err := hex.DecodeString(s)
					if err != nil || len(h) != 16 {
						return nil, fmt.Errorf("dyn: a bad UUID %q", s)
					}
					copy(u[:], h)
					return u, nil
				case "$f":
					return strconv.ParseFloat(s, 64)
				case "$m":
					inner, ok := e.(map[string]any)
					if !ok {
						return nil, fmt.Errorf("dyn: $m holds %T", e)
					}
					return decMap(inner)
				}
			}
		}
		return decMap(x)
	}
	return nil, fmt.Errorf("dyn: unexpected %T", v)
}

func decMap(x map[string]any) (any, error) {
	out := make(map[string]any, len(x))
	for k, e := range x {
		d, err := dec(e)
		if err != nil {
			return nil, err
		}
		out[k] = d
	}
	return out, nil
}

// Clone copies a value through its encoding, as a fake store keeps it,
// so values read back are what Postgres would give.
func Clone(v api.Value) (api.Value, error) {
	b, err := Marshal(v)
	if err != nil {
		return nil, err
	}
	return Unmarshal(b)
}

// CloneValues is Clone for values by name.
func CloneValues(m api.Values) (api.Values, error) {
	if m == nil {
		return nil, nil
	}
	b, err := Marshal(m)
	if err != nil {
		return nil, err
	}
	return UnmarshalValues(b)
}

// Package jsonv turns the platform's dynamic values (api.Value) into JSON
// and back, and checks JSON values against the subset of JSON Schema that
// plugins' manifests use for settings and connection configs.
package jsonv

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aiviarium/rookery/platform/api"
)

// Marshal is v as JSON. Times become RFC 3339 text, bytes base64 and
// UUIDs their canonical text: JSON has no kinds for them.
func Marshal(v api.Value) ([]byte, error) { return json.Marshal(Plain(v)) }

// Plain is v with only JSON's kinds.
func Plain(v api.Value) any {
	switch x := v.(type) {
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	case api.UUID:
		return uuidText(x)
	case [16]byte:
		return uuidText(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = Plain(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = Plain(e)
		}
		return out
	}
	return v
}

func uuidText(id [16]byte) string {
	h := hex.EncodeToString(id[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// Unmarshal reads JSON as an api.Value: whole numbers that fit are int64,
// other numbers float64.
func Unmarshal(b []byte) (api.Value, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	return fromJSON(v), nil
}

func fromJSON(v any) api.Value {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case []any:
		for i, e := range x {
			x[i] = fromJSON(e)
		}
		return x
	case map[string]any:
		for k, e := range x {
			x[k] = fromJSON(e)
		}
		return x
	}
	return v
}

// Number returns a numeric value as a float64.
func Number(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

// Problem is where a value breaks its schema, and how.
type Problem struct {
	Path    []string
	Message string
}

func (p *Problem) Error() string {
	if len(p.Path) == 0 {
		return p.Message
	}
	return strings.Join(p.Path, ".") + ": " + p.Message
}

// Check checks a value (api.Value or plain JSON) against a schema decoded
// from JSON. It knows type, properties, required, additionalProperties
// (false or a schema), items, enum, const, minLength, maxLength, pattern,
// minimum, maximum, minItems, maxItems and the formats uri and email.
// Keywords it does not know are ignored, as JSON Schema does with
// annotations. It returns the first problem, or nil.
func Check(schema any, v any) *Problem { return check(schema, Plain(v), nil) }

func fail(path []string, f string, args ...any) *Problem {
	return &Problem{Path: append([]string(nil), path...), Message: fmt.Sprintf(f, args...)}
}

func typeOf(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		if f, ok := Number(x); ok {
			if f == math.Trunc(f) && !math.IsInf(f, 0) {
				return "integer"
			}
			return "number"
		}
	}
	return "unknown"
}

func typeMatches(want string, have string) bool {
	return want == have || (want == "number" && have == "integer")
}

func check(schema any, v any, path []string) *Problem {
	s, ok := schema.(map[string]any)
	if !ok {
		if b, ok := schema.(bool); ok && !b {
			return fail(path, "no value is allowed here")
		}
		return nil
	}
	have := typeOf(v)
	switch t := s["type"].(type) {
	case string:
		if !typeMatches(t, have) {
			return fail(path, "is %s, not %s", have, t)
		}
	case []any:
		found := false
		for _, x := range t {
			if n, _ := x.(string); typeMatches(n, have) {
				found = true
			}
		}
		if !found {
			return fail(path, "is %s, which its schema does not allow", have)
		}
	}
	if e, ok := s["enum"].([]any); ok {
		found := false
		for _, x := range e {
			if equal(Plain(x), v) {
				found = true
				break
			}
		}
		if !found {
			return fail(path, "is not one of its allowed values")
		}
	}
	if c, ok := s["const"]; ok && !equal(Plain(c), v) {
		return fail(path, "is not its one allowed value")
	}
	switch x := v.(type) {
	case string:
		n := len([]rune(x))
		if m, ok := Number(s["minLength"]); ok && float64(n) < m {
			return fail(path, "is shorter than %v characters", m)
		}
		if m, ok := Number(s["maxLength"]); ok && float64(n) > m {
			return fail(path, "is longer than %v characters", m)
		}
		if p, ok := s["pattern"].(string); ok {
			re, err := regexp.Compile(p)
			if err != nil {
				return fail(path, "its schema's pattern does not compile")
			}
			if !re.MatchString(x) {
				return fail(path, "does not match %s", p)
			}
		}
		switch s["format"] {
		case "uri":
			u, err := url.Parse(x)
			if err != nil || u.Scheme == "" || (u.Host == "" && u.Opaque == "") {
				return fail(path, "is not an absolute URI")
			}
		case "email":
			if at := strings.IndexByte(x, '@'); at < 1 || at == len(x)-1 {
				return fail(path, "is not an email address")
			}
		}
	case []any:
		if m, ok := Number(s["minItems"]); ok && float64(len(x)) < m {
			return fail(path, "has fewer than %v items", m)
		}
		if m, ok := Number(s["maxItems"]); ok && float64(len(x)) > m {
			return fail(path, "has more than %v items", m)
		}
		if items, ok := s["items"]; ok {
			for i, e := range x {
				if p := check(items, e, append(path, fmt.Sprint(i))); p != nil {
					return p
				}
			}
		}
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		if req, ok := s["required"].([]any); ok {
			for _, r := range req {
				if n, _ := r.(string); n != "" {
					if _, has := x[n]; !has {
						return fail(append(path, n), "is required")
					}
				}
			}
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if ps, ok := props[k]; ok {
				if p := check(ps, x[k], append(path, k)); p != nil {
					return p
				}
				continue
			}
			if ap, ok := s["additionalProperties"]; ok {
				if b, isBool := ap.(bool); isBool && !b {
					return fail(append(path, k), "is not a field it has")
				}
				if p := check(ap, x[k], append(path, k)); p != nil {
					return p
				}
			}
		}
	default:
		if f, ok := Number(v); ok {
			if m, ok := Number(s["minimum"]); ok && f < m {
				return fail(path, "is less than %v", m)
			}
			if m, ok := Number(s["maximum"]); ok && f > m {
				return fail(path, "is more than %v", m)
			}
		}
	}
	return nil
}

func equal(a, b any) bool {
	fa, oka := Number(a)
	fb, okb := Number(b)
	if oka && okb {
		return fa == fb
	}
	ja, err1 := json.Marshal(a)
	jb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(ja, jb)
}

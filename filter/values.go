package filter

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
)

// ValueKind is the kind of a validated value.
type ValueKind int

// Value kinds.
const (
	NullValue ValueKind = iota
	TextValue
	IntValue
	FloatValue
	BoolValue
	DateValue // Time holds the day at UTC midnight
	TimeValue
	JSONValue
	TextListValue
	UUIDValue
)

// Value is a filter value, validated and normalised for its field.
type Value struct {
	Kind  ValueKind
	Text  string
	Int   int64
	Float float64
	Bool  bool
	Time  time.Time
	JSON  any
	Texts []string
	UUID  [16]byte
}

// IsNull reports whether the value is null.
func (v Value) IsNull() bool { return v.Kind == NullValue }

// Any is the value as a Go value for a SQL parameter of its column.
func (v Value) Any() any {
	switch v.Kind {
	case TextValue:
		return v.Text
	case IntValue:
		return v.Int
	case FloatValue:
		return v.Float
	case BoolValue:
		return v.Bool
	case DateValue:
		return v.Time.Format("2006-01-02")
	case TimeValue:
		return v.Time
	case JSONValue:
		return v.JSON
	case TextListValue:
		return v.Texts
	case UUIDValue:
		return v.UUID
	}
	return nil
}

// Bind validates and normalises a value for a field of kind k, as on a
// write.
func Bind(k Kind, v any) (Value, error) {
	if v == nil {
		return Value{}, nil
	}
	want := func(what string) error { return fmt.Errorf("expected %s, got %s", what, show(v)) }
	switch k.Type {
	case Bytes, Vector:
		return Value{}, want("null (this field is only filterable for null)")
	case Text:
		s, ok := v.(string)
		if !ok {
			return Value{}, want("a string")
		}
		return Value{Kind: TextValue, Text: s}, nil
	case Richtext:
		if _, ok := v.(map[string]any); !ok {
			return Value{}, want("a rich text document (an object)")
		}
		return Value{Kind: JSONValue, JSON: v}, nil
	case Integer:
		switch x := v.(type) {
		case int64:
			return Value{Kind: IntValue, Int: x}, nil
		case int:
			return Value{Kind: IntValue, Int: int64(x)}, nil
		case uint64:
			if x <= math.MaxInt64 {
				return Value{Kind: IntValue, Int: int64(x)}, nil
			}
		case json.Number:
			if i, err := x.Int64(); err == nil {
				return Value{Kind: IntValue, Int: i}, nil
			}
			if f, err := x.Float64(); err == nil && f == math.Trunc(f) && math.Abs(f) < 9.0e15 {
				return Value{Kind: IntValue, Int: int64(f)}, nil
			}
		case float64:
			if x == math.Trunc(x) && math.Abs(x) < 9.0e15 {
				return Value{Kind: IntValue, Int: int64(x)}, nil
			}
		}
		return Value{}, want("an integer")
	case Number:
		f, ok := number(v)
		if !ok {
			if u, isU := v.(uint64); isU {
				return Value{Kind: FloatValue, Float: float64(u)}, nil
			}
			return Value{}, want("a number")
		}
		return Value{Kind: FloatValue, Float: f}, nil
	case Boolean:
		b, ok := v.(bool)
		if !ok {
			return Value{}, want("a boolean")
		}
		return Value{Kind: BoolValue, Bool: b}, nil
	case Date:
		s, ok := v.(string)
		if !ok {
			return Value{}, want("a date (YYYY-MM-DD)")
		}
		d, err := time.Parse("2006-01-02", s)
		if err != nil {
			return Value{}, want("a date (YYYY-MM-DD)")
		}
		return Value{Kind: DateValue, Time: d}, nil
	case Datetime:
		switch x := v.(type) {
		case time.Time:
			return Value{Kind: TimeValue, Time: x.UTC()}, nil
		case string:
			t, err := ParseDatetime(x)
			if err == nil {
				return Value{Kind: TimeValue, Time: t}, nil
			}
		}
		return Value{}, want("an RFC 3339 date-time")
	case Enum:
		s, ok := v.(string)
		if !ok {
			return Value{}, want("a string")
		}
		for _, x := range k.Values {
			if x == s {
				return Value{Kind: TextValue, Text: s}, nil
			}
		}
		return Value{}, fmt.Errorf("%q is not one of %s", s, strings.Join(k.Values, ", "))
	case JSON:
		return Value{Kind: JSONValue, JSON: v}, nil
	case Ref:
		s, ok := v.(string)
		if !ok {
			return Value{}, want("a reference")
		}
		r, err := NormalizeRef(s, k.To)
		if err != nil {
			return Value{}, err
		}
		return Value{Kind: TextValue, Text: r}, nil
	case Refs:
		items, ok := v.([]any)
		if !ok {
			return Value{}, want("a list of references")
		}
		var out []string
		for _, it := range items {
			s, ok := it.(string)
			if !ok {
				return Value{}, want("a list of references")
			}
			r, err := NormalizeRef(s, k.To)
			if err != nil {
				return Value{}, err
			}
			dup := false
			for _, o := range out {
				if o == r {
					dup = true
				}
			}
			if !dup {
				out = append(out, r)
			}
		}
		return Value{Kind: TextListValue, Texts: out}, nil
	case UUID:
		switch x := v.(type) {
		case [16]byte:
			return Value{Kind: UUIDValue, UUID: x}, nil
		case string:
			if id, ok := ParseUUID(x); ok {
				return Value{Kind: UUIDValue, UUID: id}, nil
			}
		}
		return Value{}, want("a UUID")
	}
	return Value{}, want("a value")
}

func show(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// ParseDatetime reads an RFC 3339 date-time, any offset, as UTC.
func ParseDatetime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// ParseUUID reads a UUID in its 8-4-4-4-12 form or as 32 hex digits,
// in either case.
func ParseUUID(s string) ([16]byte, bool) {
	var id [16]byte
	h := s
	if len(s) == 36 {
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return id, false
		}
		h = s[0:8] + s[9:13] + s[14:18] + s[19:23] + s[24:]
	}
	if len(h) != 32 {
		return id, false
	}
	if _, err := hex.Decode(id[:], []byte(h)); err != nil {
		return id, false
	}
	return id, true
}

// FormatUUID writes a UUID in its 8-4-4-4-12 form.
func FormatUUID(id [16]byte) string {
	h := hex.EncodeToString(id[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// ValidScheme reports whether s is a URI scheme of an entity: a lowercase
// letter, then lowercase letters, digits, +, - and ., at most 32.
func ValidScheme(s string) bool {
	if s == "" || len(s) > 32 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, c := range s[1:] {
		if !lowerDigit(c) && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// ParseReference checks an entity URI scheme://id and returns its parts.
func ParseReference(s string) (scheme, id string, err error) {
	scheme, id, ok := strings.Cut(s, "://")
	if !ok {
		return "", "", fmt.Errorf("not an entity URI: %q", s)
	}
	if !ValidScheme(scheme) {
		return "", "", fmt.Errorf("bad scheme in URI %q", s)
	}
	if id == "" || len(id) > 512 || strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", "", fmt.Errorf("bad id in URI %q", s)
	}
	return scheme, id, nil
}

// NormalizeRef checks a reference: a URI against to, when set; a bare id
// becomes to://id.
func NormalizeRef(v, to string) (string, error) {
	if strings.Contains(v, "://") {
		scheme, _, err := ParseReference(v)
		if err != nil {
			return "", err
		}
		if to != "" && scheme != to {
			return "", fmt.Errorf("expected a %s:// reference, got %q", to, v)
		}
		return v, nil
	}
	if to == "" {
		return "", fmt.Errorf("expected an entity URI, got %q", v)
	}
	r := to + "://" + v
	if _, _, err := ParseReference(r); err != nil {
		return "", err
	}
	return r, nil
}

func lowerDigit(c rune) bool { return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' }

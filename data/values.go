package data

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/filter"
	"github.com/aiviarium/magpie/internal/dyn"
)

// Normalize checks a value for a field and returns what its column
// takes: nil for null.
func (f *FieldDef) Normalize(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	want := func(what string) error { return fmt.Errorf("%s takes %s, not %T: %w", f.Name, what, v, api.ErrInvalid) }
	switch f.Type {
	case "text", "longtext", "path", "enum":
		s, ok := v.(string)
		if !ok {
			return nil, want("text")
		}
		if f.Type == "enum" && !Contains(f.enum, s) {
			return nil, fmt.Errorf("%s: %q is not one of %s: %w", f.Name, s, strings.Join(f.enum, ", "), api.ErrInvalid)
		}
		n := utf8.RuneCountInString(s)
		if f.MinLength != nil && n < *f.MinLength || f.MaxLength != nil && n > *f.MaxLength {
			return nil, fmt.Errorf("%s: %d characters is out of its bounds: %w", f.Name, n, api.ErrInvalid)
		}
		if f.pattern != nil && !f.pattern.MatchString(s) {
			return nil, fmt.Errorf("%s: %q does not match %s: %w", f.Name, s, f.Pattern, api.ErrInvalid)
		}
		if strings.ContainsRune(s, 0) {
			return nil, fmt.Errorf("%s: text holds no NUL: %w", f.Name, api.ErrInvalid)
		}
		return s, nil
	case "blob":
		switch x := v.(type) {
		case api.UUID:
			return filter.FormatUUID(x), nil
		case [16]byte:
			return filter.FormatUUID(x), nil
		case string:
			if id, ok := filter.ParseUUID(x); ok {
				return filter.FormatUUID(id), nil
			}
		}
		return nil, want("a blob id")
	case "ref":
		s, ok := v.(string)
		if !ok {
			return nil, want("a reference")
		}
		r, err := filter.NormalizeRef(s, f.To)
		if err != nil {
			return nil, fmt.Errorf("%s: %v: %w", f.Name, err, api.ErrInvalid)
		}
		return r, nil
	case "refs":
		l, ok := v.([]any)
		if !ok {
			return nil, want("a list of references")
		}
		out := []string{}
		for _, e := range l {
			s, ok := e.(string)
			if !ok {
				return nil, want("a list of references")
			}
			r, err := filter.NormalizeRef(s, f.To)
			if err != nil {
				return nil, fmt.Errorf("%s: %v: %w", f.Name, err, api.ErrInvalid)
			}
			if !Contains(out, r) {
				out = append(out, r)
			}
		}
		return out, nil
	case "integer":
		var i int64
		switch x := v.(type) {
		case int64:
			i = x
		case int:
			i = int64(x)
		case uint64:
			if x > math.MaxInt64 {
				return nil, want("an integer")
			}
			i = int64(x)
		case float64:
			if x != math.Trunc(x) || math.Abs(x) > 9e15 {
				return nil, want("an integer")
			}
			i = int64(x)
		default:
			return nil, want("an integer")
		}
		if f.Min != nil && float64(i) < *f.Min || f.Max != nil && float64(i) > *f.Max {
			return nil, fmt.Errorf("%s: %d is out of its bounds: %w", f.Name, i, api.ErrInvalid)
		}
		return i, nil
	case "number":
		var x float64
		switch n := v.(type) {
		case float64:
			x = n
		case int64:
			x = float64(n)
		case int:
			x = float64(n)
		case uint64:
			x = float64(n)
		default:
			return nil, want("a number")
		}
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, want("a finite number")
		}
		if f.Min != nil && x < *f.Min || f.Max != nil && x > *f.Max {
			return nil, fmt.Errorf("%s: %v is out of its bounds: %w", f.Name, x, api.ErrInvalid)
		}
		return x, nil
	case "boolean":
		b, ok := v.(bool)
		if !ok {
			return nil, want("a boolean")
		}
		return b, nil
	case "date":
		switch x := v.(type) {
		case string:
			if _, err := time.Parse("2006-01-02", x); err == nil {
				return x, nil
			}
		case time.Time:
			return x.UTC().Format("2006-01-02"), nil
		}
		return nil, want("a date, YYYY-MM-DD")
	case "datetime":
		switch x := v.(type) {
		case time.Time:
			return x.UTC(), nil
		case string:
			if t, err := filter.ParseDatetime(x); err == nil {
				return t, nil
			}
		}
		return nil, want("a time")
	case "json":
		b, err := dyn.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %v: %w", f.Name, err, api.ErrInvalid)
		}
		return string(b), nil
	case "richtext":
		if _, ok := v.(map[string]any); !ok {
			return nil, want("a rich text document (a map)")
		}
		b, err := dyn.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %v: %w", f.Name, err, api.ErrInvalid)
		}
		return string(b), nil
	case "bytes":
		b, ok := v.([]byte)
		if !ok {
			return nil, want("bytes")
		}
		max := f.MaxBytes
		if max == 0 {
			max = 1 << 20
		}
		if len(b) > max {
			return nil, fmt.Errorf("%s: %d bytes is over its %d: %w", f.Name, len(b), max, api.ErrInvalid)
		}
		return b, nil
	case "vector":
		l, ok := v.([]any)
		if !ok || len(l) != f.Dimensions {
			return nil, want(fmt.Sprintf("a list of %d numbers", f.Dimensions))
		}
		out := make([]float64, len(l))
		for i, e := range l {
			switch n := e.(type) {
			case float64:
				out[i] = n
			case int64:
				out[i] = float64(n)
			default:
				return nil, want("a list of numbers")
			}
		}
		return out, nil
	case "sequence":
		return nil, fmt.Errorf("%s is a sequence, which the store numbers: %w", f.Name, api.ErrInvalid)
	}
	return nil, want("a value")
}

// SameDefs reports whether two declarations are the same, as parsed.
func SameDefs(a, b []CollectionDef) bool { return reflect.DeepEqual(strip(a), strip(b)) }

func strip(ds []CollectionDef) []CollectionDef {
	out := make([]CollectionDef, len(ds))
	for i, d := range ds {
		d.Fields = append([]FieldDef(nil), d.Fields...)
		for j := range d.Fields {
			d.Fields[j].enum, d.Fields[j].pattern = nil, nil
		}
		out[i] = d
	}
	return out
}

// AppURI is an app's resource, the container of its global rows.
func AppURI(app string) string { return "app://" + app }

// ParseDeclarations reads declarations written as JSON and checks them.
func ParseDeclarations(b []byte) (Declarations, error) {
	var raw struct {
		Collections json.RawMessage `json:"collections"`
		SpaceKinds  []SpaceKindDef  `json:"spaceKinds"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return Declarations{}, fmt.Errorf("the declarations: %v: %w", err, api.ErrInvalid)
	}
	cols, err := ParseCollections(raw.Collections)
	if err != nil {
		return Declarations{}, err
	}
	return Declarations{Collections: cols, SpaceKinds: raw.SpaceKinds}, nil
}

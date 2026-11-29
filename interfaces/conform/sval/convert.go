package sval

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/value"
)

// Values by name and Sparrow values of a facet's types, both ways. Plain
// values are what JSON gives and what a profile or a form holds: text,
// bool, int64, float64, []any and map[string]any, with structs as maps by
// field name, enums by value name and unions as {variant: value}. They let
// a caller that knows a type only from a peer's schema, such as the CLI or
// the hub relaying a form, build and print values of it.

// TypeOf finds a facet's type by name.
func TypeOf(f *schema.Facet, name string) *schema.TypeDef {
	for i := range f.Types {
		if f.Types[i].Name == name {
			return &f.Types[i]
		}
	}
	return nil
}

func typeByID(f *schema.Facet, id uint64) *schema.TypeDef {
	for i := range f.Types {
		if f.Types[i].ID == id {
			return &f.Types[i]
		}
	}
	return nil
}

func sigilName(f *schema.Facet, id uint64) string {
	for _, s := range f.Sigils {
		if s.ID == id {
			n := s.Name
			if i := strings.LastIndexByte(n, '.'); i >= 0 {
				n = n[i+1:]
			}
			return n
		}
	}
	return ""
}

func enumSigil(f *schema.Facet, td *schema.TypeDef, name string) (uint64, bool) {
	for _, id := range td.Values {
		if sigilName(f, id) == name {
			return id, true
		}
	}
	return 0, false
}

// EnumNames are an enum's value names, in order.
func EnumNames(f *schema.Facet, td *schema.TypeDef) []string {
	out := make([]string, 0, len(td.Values))
	for _, id := range td.Values {
		out = append(out, sigilName(f, id))
	}
	return out
}

// FromPlain converts a plain value to a Sparrow value of type t. Struct
// fields it does not know and missing required fields are errors.
func FromPlain(f *schema.Facet, t schema.TypeRef, v any) (any, error) {
	return fromPlain(f, t, v, "")
}

func at(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func fromPlain(f *schema.Facet, t schema.TypeRef, v any, path string) (any, error) {
	bad := func(want string) error {
		if path == "" {
			return fmt.Errorf("the value is %s, not %T", want, v)
		}
		return fmt.Errorf("%s is %s, not %T", path, want, v)
	}
	switch t.Kind {
	case schema.RefOptional:
		if v == nil {
			return nil, nil
		}
		return fromPlain(f, *t.Elem, v, path)
	case schema.RefList:
		l, ok := v.([]any)
		if !ok {
			return nil, bad("a list")
		}
		out := make([]any, len(l))
		for i, x := range l {
			y, err := fromPlain(f, *t.Elem, x, fmt.Sprintf("%s[%d]", path, i))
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
		for _, k := range sortedKeys(m) {
			kv, err := fromPlain(f, *t.Key, k, path+".key")
			if err != nil {
				return nil, err
			}
			y, err := fromPlain(f, *t.Elem, m[k], at(path, k))
			if err != nil {
				return nil, err
			}
			out = append(out, cbor.Pair{Key: kv, Value: y})
		}
		return out, nil
	case schema.RefNamed:
	default:
		return nil, fmt.Errorf("%s: a stream has no plain value", path)
	}
	switch t.ID {
	case schema.TypeUnit:
		return nil, nil
	case schema.TypeBool:
		if b, ok := v.(bool); ok {
			return b, nil
		}
		return nil, bad("true or false")
	case schema.TypeInt:
		if i, ok := plainInt(v); ok {
			return i, nil
		}
		return nil, bad("a whole number")
	case schema.TypeUint:
		if i, ok := plainInt(v); ok && i >= 0 {
			return uint64(i), nil
		}
		if u, ok := v.(uint64); ok {
			return u, nil
		}
		return nil, bad("a whole number, 0 or more")
	case schema.TypeFloat32, schema.TypeFloat64:
		switch x := v.(type) {
		case float64:
			return x, nil
		case int64:
			return float64(x), nil
		case int:
			return float64(x), nil
		}
		return nil, bad("a number")
	case schema.TypeString:
		if s, ok := v.(string); ok {
			return s, nil
		}
		return nil, bad("text")
	case schema.TypeBytes:
		switch x := v.(type) {
		case []byte:
			return x, nil
		case string:
			return []byte(x), nil
		}
		return nil, bad("bytes")
	case schema.TypeTimestamp:
		switch x := v.(type) {
		case time.Time:
			return x, nil
		case string:
			tm, err := time.Parse(time.RFC3339Nano, x)
			if err != nil {
				return nil, bad("an RFC 3339 time")
			}
			return tm, nil
		}
		return nil, bad("a time")
	case schema.TypeUUID:
		switch x := v.(type) {
		case value.UUID:
			return x, nil
		case string:
			b, err := hex.DecodeString(strings.ReplaceAll(x, "-", ""))
			if err != nil || len(b) != 16 {
				return nil, bad("a UUID")
			}
			var u value.UUID
			copy(u[:], b)
			return u, nil
		}
		return nil, bad("a UUID")
	}
	td := typeByID(f, t.ID)
	if td == nil {
		return nil, fmt.Errorf("%s: facet %s has no type %d", path, f.Name, t.ID)
	}
	switch td.Kind {
	case schema.KindAlias:
		return fromPlain(f, td.Target, v, path)
	case schema.KindEnum:
		s, ok := v.(string)
		if !ok {
			return nil, bad("one of " + strings.Join(EnumNames(f, td), ", "))
		}
		id, ok := enumSigil(f, td, s)
		if !ok {
			return nil, fmt.Errorf("%s is one of %s, not %s", orValue(path), strings.Join(EnumNames(f, td), ", "), s)
		}
		return id, nil
	case schema.KindUnion:
		m, ok := v.(map[string]any)
		if !ok || len(m) != 1 {
			return nil, bad("one variant, {name: value}")
		}
		for name, x := range m {
			fd := field(td, name)
			if fd == nil {
				return nil, fmt.Errorf("%s has no variant %s", orValue(path), name)
			}
			y, err := fromPlain(f, fd.Type, x, at(path, name))
			if err != nil {
				return nil, err
			}
			return value.Union{Tag: fd.Tag, Value: y}, nil
		}
	case schema.KindStruct:
		m, ok := v.(map[string]any)
		if !ok {
			return nil, bad("a struct of fields by name")
		}
		return StructFromPlain(f, td, m, path)
	}
	return nil, fmt.Errorf("%s: type %d has an unknown kind", path, t.ID)
}

func orValue(path string) string {
	if path == "" {
		return "the value"
	}
	return path
}

// StructFromPlain converts fields by name to a struct value of td.
func StructFromPlain(f *schema.Facet, td *schema.TypeDef, m map[string]any, path string) (value.Struct, error) {
	out := value.Struct{}
	for _, name := range sortedKeys(m) {
		fd := field(td, name)
		if fd == nil {
			return nil, fmt.Errorf("%s has no field %s", structName(td, path), name)
		}
		if m[name] == nil {
			continue
		}
		y, err := fromPlain(f, fd.Type, m[name], at(path, name))
		if err != nil {
			return nil, err
		}
		if y != nil {
			out[fd.Tag] = y
		}
	}
	for _, fd := range td.Fields {
		if _, ok := out[fd.Tag]; ok || fd.Removed() || fd.Optional() {
			continue
		}
		switch resolve(f, fd.Type).Kind {
		case schema.RefList:
			out[fd.Tag] = []any{}
		case schema.RefMap:
			out[fd.Tag] = cbor.Map{}
		default:
			return nil, fmt.Errorf("%s needs %s", structName(td, path), fd.Name)
		}
	}
	return out, nil
}

// resolve follows aliases.
func resolve(f *schema.Facet, t schema.TypeRef) schema.TypeRef {
	for i := 0; i < 16 && t.Kind == schema.RefNamed; i++ {
		td := typeByID(f, t.ID)
		if td == nil || td.Kind != schema.KindAlias {
			break
		}
		t = td.Target
	}
	return t
}

func structName(td *schema.TypeDef, path string) string {
	if path == "" {
		return td.Name
	}
	return path
}

func plainInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case uint64:
		if x <= math.MaxInt64 {
			return int64(x), true
		}
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x), true
		}
	}
	return 0, false
}

func sortedKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// ToPlain converts a Sparrow value of type t to a plain value: structs
// as maps by field name, enums by value name, UUIDs as hex, bytes as
// text when they are UTF-8 and base64 otherwise. It is what --json
// prints, so output follows the schema without a hand-written struct.
func ToPlain(f *schema.Facet, t schema.TypeRef, v any) any {
	switch t.Kind {
	case schema.RefOptional:
		if v == nil {
			return nil
		}
		return ToPlain(f, *t.Elem, v)
	case schema.RefList:
		l, _ := v.([]any)
		out := make([]any, len(l))
		for i, x := range l {
			out[i] = ToPlain(f, *t.Elem, x)
		}
		return out
	case schema.RefMap:
		out := map[string]any{}
		for k, x := range AnyMap(v) {
			out[k] = ToPlain(f, *t.Elem, x)
		}
		return out
	case schema.RefNamed:
	default:
		return nil
	}
	switch t.ID {
	case schema.TypeUUID:
		if u, ok := v.(value.UUID); ok {
			return hex.EncodeToString(u[:])
		}
		return v
	case schema.TypeBytes:
		if b, ok := v.([]byte); ok {
			if strings.ToValidUTF8(string(b), "�") == string(b) {
				return string(b)
			}
			return base64.StdEncoding.EncodeToString(b)
		}
		return v
	case schema.TypeTimestamp:
		if c, ok := v.(cbor.Time); ok {
			return c.Time().UTC()
		}
		return v
	}
	if t.ID <= schema.MaxBuiltinType {
		return v
	}
	td := typeByID(f, t.ID)
	if td == nil {
		return v
	}
	switch td.Kind {
	case schema.KindAlias:
		return ToPlain(f, td.Target, v)
	case schema.KindEnum:
		if id, ok := v.(uint64); ok {
			if n := sigilName(f, id); n != "" {
				return n
			}
		}
		return v
	case schema.KindUnion:
		u, ok := v.(value.Union)
		if !ok {
			return v
		}
		if td.Name == "Value" {
			// A Value is the plain value it holds.
			if x, err := ValueIn(New(f), u); err == nil {
				if id, ok := x.(value.UUID); ok {
					return hex.EncodeToString(id[:])
				}
				return x
			}
		}
		if fd := td.Field(u.Tag); fd != nil {
			return map[string]any{fd.Name: ToPlain(f, fd.Type, u.Value)}
		}
		return nil
	case schema.KindStruct:
		s, _ := v.(value.Struct)
		out := map[string]any{}
		for _, fd := range td.Fields {
			if fd.Removed() {
				continue
			}
			if x, ok := s[fd.Tag]; ok {
				out[fd.Name] = ToPlain(f, fd.Type, x)
			}
		}
		return out
	}
	return v
}

// ParseText reads one value of type t from the command line: text as it
// is for text, true/false, numbers, enum value names, comma-separated
// lists of those, and JSON for anything else.
func ParseText(f *schema.Facet, t schema.TypeRef, s string) (any, error) {
	plain, err := textPlain(f, t, s)
	if err != nil {
		return nil, err
	}
	return FromPlain(f, t, plain)
}

func textPlain(f *schema.Facet, t schema.TypeRef, s string) (any, error) {
	switch t.Kind {
	case schema.RefOptional:
		if s == "" {
			return nil, nil
		}
		return textPlain(f, *t.Elem, s)
	case schema.RefList:
		if strings.HasPrefix(strings.TrimSpace(s), "[") {
			return jsonPlain(s)
		}
		out := []any{}
		if s == "" {
			return out, nil
		}
		for _, x := range strings.Split(s, ",") {
			y, err := textPlain(f, *t.Elem, strings.TrimSpace(x))
			if err != nil {
				return nil, err
			}
			out = append(out, y)
		}
		return out, nil
	case schema.RefNamed:
	default:
		return jsonPlain(s)
	}
	switch t.ID {
	case schema.TypeString, schema.TypeBytes, schema.TypeUUID, schema.TypeTimestamp:
		return s, nil
	case schema.TypeBool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return nil, fmt.Errorf("%q is not true or false", s)
		}
		return b, nil
	case schema.TypeInt, schema.TypeUint:
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%q is not a whole number", s)
		}
		return i, nil
	case schema.TypeFloat32, schema.TypeFloat64:
		x, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, fmt.Errorf("%q is not a number", s)
		}
		return x, nil
	}
	if td := typeByID(f, t.ID); td != nil {
		switch td.Kind {
		case schema.KindAlias:
			return textPlain(f, td.Target, s)
		case schema.KindEnum:
			return s, nil
		}
	}
	return jsonPlain(s)
}

func jsonPlain(s string) (any, error) {
	var v any
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		return nil, fmt.Errorf("%q is not JSON", s)
	}
	return numbers(v), nil
}

func numbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case []any:
		for i := range x {
			x[i] = numbers(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = numbers(x[k])
		}
	}
	return v
}

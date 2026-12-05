package data

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/filter"
	"github.com/aiviarium/rookery/platform/internal/dyn"
)

// quote is a SQL identifier.
func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// sysColumns are the system fields by their names in rows.
var sysColumns = map[string]string{"id": "id", "spaceId": "space_id", "userId": "user_id", "createdAt": "created_at",
	"updatedAt": "updated_at", "createdBy": "created_by", "updatedBy": "updated_by", "rev": "rev",
	"deletedAt": "deleted_at", "seq": "seq"}

// Fields is the filter's view of a collection: its fields and system
// fields.
func (c *Collection) Kind(field string) (filter.Kind, bool) {
	switch field {
	case "id":
		return filter.Kind{Type: filter.UUID}, true
	case "createdAt":
		return filter.Kind{Type: filter.Datetime}, true
	case "createdBy":
		return filter.Kind{Type: filter.Text}, true
	case "spaceId":
		return filter.Kind{Type: filter.UUID}, c.Def.scope() == ScopeSpace
	case "userId":
		return filter.Kind{Type: filter.UUID}, c.Def.scope() == ScopeUser
	case "seq":
		return filter.Kind{Type: filter.Integer}, c.Def.IsLog()
	case "updatedAt":
		return filter.Kind{Type: filter.Datetime}, !c.Def.IsLog()
	case "updatedBy":
		return filter.Kind{Type: filter.Text}, !c.Def.IsLog()
	case "rev":
		return filter.Kind{Type: filter.Integer}, !c.Def.IsLog()
	case "deletedAt":
		return filter.Kind{Type: filter.Datetime}, c.Def.Trash
	}
	if f := c.Def.Field(field); f != nil {
		return f.kind(), true
	}
	return filter.Kind{}, false
}

// column is the SQL of a field's column, qualified by alias when set.
func (c *Collection) column(field, alias string) string {
	col, ok := sysColumns[field]
	if !ok {
		col = quote(field)
	}
	if alias != "" {
		return alias + "." + col
	}
	return col
}

// args collects SQL parameters.
type args []any

func (a *args) add(v any) string {
	*a = append(*a, v)
	return fmt.Sprintf("$%d", len(*a))
}

// cast is the cast a parameter of a kind gets.
func cast(k filter.Kind) string {
	switch k.Type {
	case filter.Integer:
		return "::bigint"
	case filter.Number:
		return "::float8"
	case filter.Boolean:
		return "::boolean"
	case filter.Date:
		return "::date"
	case filter.Datetime:
		return "::timestamptz"
	case filter.JSON, filter.Richtext:
		return "::jsonb"
	case filter.Refs:
		return "::text[]"
	case filter.UUID:
		return "::uuid"
	}
	return "::text"
}

// compiler compiles filters of a collection, adding to a.
func (c *Collection) compiler(a *args, alias string) filter.Compiler {
	return filter.Compiler{
		Column: func(f string) string { return c.column(f, alias) },
		Param: func(k filter.Kind, v filter.Value) string {
			x := v.Any()
			if k.Type == filter.JSON || k.Type == filter.Richtext {
				x = string(dyn.MustMarshal(apiValue(x)))
			}
			if k.Type == filter.UUID {
				x = v.UUID
			}
			return a.add(x) + cast(k)
		},
	}
}

// apiValue makes a JSON-shaped filter value an api.Value for dyn.
func apiValue(v any) api.Value {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = apiValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = apiValue(e)
		}
		return out
	}
	return fromJSON(v)
}

// normalize checks a value for a field and returns what its column
// takes: nil for null.
func (f *FieldDef) normalize(v any) (any, error) {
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
		if f.Type == "enum" && !contains(f.enum, s) {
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
			if !contains(out, r) {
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

// selectSQL is how a field's column is read, so that rows scan the same
// way: dates as text, JSON as text.
func (f *FieldDef) selectSQL(alias string) string {
	col := quote(f.Name)
	if alias != "" {
		col = alias + "." + col
	}
	switch f.Type {
	case "date":
		return "to_char(" + col + ", 'YYYY-MM-DD')"
	case "json", "richtext":
		return col + "::text"
	}
	return col
}

// valueOut is a scanned column as an api.Value.
func (f *FieldDef) valueOut(v any) (api.Value, error) {
	if v == nil {
		return nil, nil
	}
	switch f.Type {
	case "json", "richtext":
		s, _ := v.(string)
		return dyn.Unmarshal([]byte(s))
	case "refs":
		return toAnyList(v), nil
	case "vector":
		return toAnyList(v), nil
	case "datetime":
		if t, ok := v.(time.Time); ok {
			return t.UTC(), nil
		}
	}
	return v, nil
}

func toAnyList(v any) []any {
	switch l := v.(type) {
	case []any:
		return l
	case []string:
		out := make([]any, len(l))
		for i, s := range l {
			out[i] = s
		}
		return out
	case []float64:
		out := make([]any, len(l))
		for i, s := range l {
			out[i] = s
		}
		return out
	}
	return []any{}
}

// searchText is the text search reads of a row's values.
func (c *Collection) searchText(vals api.Values) string {
	var parts []string
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		if !f.Search {
			continue
		}
		switch x := vals[f.Name].(type) {
		case string:
			parts = append(parts, x)
		case map[string]any:
			parts = append(parts, richText(x))
		}
	}
	return strings.Join(parts, " ")
}

// richText is the plain text of a ProseMirror document.
func richText(v any) string {
	var b strings.Builder
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if s, ok := x["text"].(string); ok {
				b.WriteString(s)
				b.WriteByte(' ')
			}
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if k == "content" {
					walk(x[k])
				}
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(v)
	return strings.TrimSpace(b.String())
}

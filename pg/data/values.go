package data

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/filter"
	"github.com/aiviarium/magpie/internal/dyn"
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
		return filter.Kind{Type: filter.UUID}, c.Def.ScopeOf() == data.ScopeSpace
	case "userId":
		return filter.Kind{Type: filter.UUID}, c.Def.ScopeOf() == data.ScopeUser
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
		return f.Kind(), true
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
	return data.FromJSON(v)
}

// selectSQL is how a field's column is read, so that rows scan the same
// way: dates as text, JSON as text.
func selectSQL(f *data.FieldDef, alias string) string {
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
func valueOut(f *data.FieldDef, v any) (api.Value, error) {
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

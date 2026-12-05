package data

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/filter"
)

// Scope is whom a collection's rows belong to.
type Scope string

// Scopes.
const (
	ScopeSpace  Scope = "space"
	ScopeUser   Scope = "user"
	ScopeGlobal Scope = "global"
)

// CollectionDef is a collection of a plugin.
type CollectionDef struct {
	Name      string     `json:"name"`
	Scope     Scope      `json:"scope,omitempty"`
	Entity    *EntityDef `json:"entity,omitempty"`
	Access    *AccessDef `json:"access,omitempty"`
	History   bool       `json:"history,omitempty"`
	Trash     bool       `json:"trash,omitempty"`
	Fields    []FieldDef `json:"fields"`
	Indexes   [][]string `json:"indexes,omitempty"`
	Unique    [][]string `json:"unique,omitempty"`
	Kind      string     `json:"kind,omitempty"` // "regular" (the default) or "log"
	Retention *Retention `json:"retention,omitempty"`
	Partition string     `json:"partition,omitempty"`
}

// Retention is how long a log collection keeps rows.
type Retention struct {
	Days int `json:"days"`
}

// EntityDef makes rows entities: a URI <scheme>://<row id>, a title and
// the rest, which rookery.entities indexes.
type EntityDef struct {
	Scheme   string          `json:"scheme"`
	Title    string          `json:"title"`
	Subtitle string          `json:"subtitle,omitempty"`
	Icon     string          `json:"icon,omitempty"`
	Parent   string          `json:"parent,omitempty"`
	Private  string          `json:"private,omitempty"`
	Text     json.RawMessage `json:"text,omitempty"`
}

// AccessDef is the level reading, writing and deleting need, on the
// row's space (space scope) or on the row (global scope).
type AccessDef struct {
	Read   string `json:"read,omitempty"`
	Write  string `json:"write,omitempty"`
	Delete string `json:"delete,omitempty"`
	Admin  bool   `json:"admin,omitempty"`
}

// FieldDef is one field of a collection.
type FieldDef struct {
	Name            string              `json:"name"`
	Type            string              `json:"type"`
	Values          []json.RawMessage   `json:"values,omitempty"` // enum: strings or {value, title, tone}
	To              string              `json:"to,omitempty"`     // ref, refs
	Per             Scope               `json:"per,omitempty"`    // sequence
	MaxBytes        int                 `json:"maxBytes,omitempty"`
	Dimensions      int                 `json:"dimensions,omitempty"`
	Metric          string              `json:"metric,omitempty"`
	Transitions     map[string][]string `json:"transitions,omitempty"`
	Search          bool                `json:"search,omitempty"`
	Index           json.RawMessage     `json:"index,omitempty"` // true/false, or hnsw/none for vectors
	Unique          bool                `json:"unique,omitempty"`
	CaseInsensitive bool                `json:"caseInsensitive,omitempty"`
	Required        bool                `json:"required,omitempty"`
	Min             *float64            `json:"min,omitempty"`
	Max             *float64            `json:"max,omitempty"`
	MinLength       *int                `json:"minLength,omitempty"`
	MaxLength       *int                `json:"maxLength,omitempty"`
	Pattern         string              `json:"pattern,omitempty"`
	Default         json.RawMessage     `json:"default,omitempty"`
	Title           string              `json:"title,omitempty"`
	Label           string              `json:"label,omitempty"`
	Description     string              `json:"description,omitempty"`
	Format          string              `json:"format,omitempty"`
	VisibleWhen     json.RawMessage     `json:"visibleWhen,omitempty"`
	EditableWhen    json.RawMessage     `json:"editableWhen,omitempty"`

	enum    []string
	pattern *regexp.Regexp
}

var fieldTypes = map[string]string{
	"bytes": "bytea", "blob": "text", "vector": "double precision[]", "text": "text", "longtext": "text",
	"richtext": "jsonb", "integer": "bigint", "number": "double precision", "boolean": "boolean", "date": "date",
	"datetime": "timestamptz", "enum": "text", "json": "jsonb", "ref": "text", "refs": "text[]", "path": "text",
	"sequence": "bigint",
}

// reserved are names a field may not have: the system fields in both
// spellings and the filter's operators.
var reserved = map[string]bool{"id": true, "space_id": true, "spaceId": true, "user_id": true, "userId": true,
	"created_at": true, "createdAt": true, "updated_at": true, "updatedAt": true, "created_by": true, "createdBy": true,
	"updated_by": true, "updatedBy": true, "rev": true, "deleted_at": true, "deletedAt": true, "seq": true,
	"and": true, "or": true, "not": true}

func validIdent(s string, max int) bool {
	if s == "" || len(s) > max || !letter(rune(s[0])) {
		return false
	}
	for _, c := range s {
		if !letter(c) && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func letter(c rune) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// ValidPlugin checks a plugin id: lowercase letters, digits and -,
// starting with a letter, at most 40.
func ValidPlugin(id string) error {
	ok := id != "" && len(id) <= 40 && id[0] >= 'a' && id[0] <= 'z'
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			ok = false
		}
	}
	if !ok {
		return fmt.Errorf("bad plugin id %q: lowercase letters, digits and -, starting with a letter: %w", id, api.ErrInvalid)
	}
	return nil
}

// Rookery is the namespace of Rookery's own data, which rookery.data
// never writes.
const Rookery = "rookery"

// Schema is the Postgres schema of a plugin's collections.
func Schema(plugin string) string { return "p_" + strings.ReplaceAll(plugin, "-", "_") }

// IsLog reports whether the collection is a log.
func (d *CollectionDef) IsLog() bool { return d.Kind == "log" }

func (d *CollectionDef) scope() Scope {
	if d.Scope == "" {
		return ScopeSpace
	}
	return d.Scope
}

// Field returns a field by name.
func (d *CollectionDef) Field(name string) *FieldDef {
	for i := range d.Fields {
		if d.Fields[i].Name == name {
			return &d.Fields[i]
		}
	}
	return nil
}

func (d *CollectionDef) access() AccessDef {
	a := AccessDef{Read: "view", Write: "use"}
	if d.Access != nil {
		if d.Access.Read != "" {
			a.Read = d.Access.Read
		}
		if d.Access.Write != "" {
			a.Write = d.Access.Write
		}
		a.Delete, a.Admin = d.Access.Delete, d.Access.Admin
	}
	if a.Delete == "" {
		a.Delete = a.Write
	}
	return a
}

func level(s string) api.Level {
	l, _ := api.ParseLevel(s)
	return l
}

// EnumValues is an enum field's values.
func (f *FieldDef) EnumValues() []string { return f.enum }

func (f *FieldDef) indexed() bool { return bytes.Equal(bytes.TrimSpace(f.Index), []byte("true")) }

func (f *FieldDef) sqlType() string { return fieldTypes[f.Type] }

// kind is the filter's kind of a field.
func (f *FieldDef) kind() filter.Kind {
	switch f.Type {
	case "bytes":
		return filter.Kind{Type: filter.Bytes}
	case "vector":
		return filter.Kind{Type: filter.Vector}
	case "blob", "text", "longtext", "path":
		return filter.Kind{Type: filter.Text}
	case "richtext":
		return filter.Kind{Type: filter.Richtext}
	case "integer", "sequence":
		return filter.Kind{Type: filter.Integer}
	case "number":
		return filter.Kind{Type: filter.Number}
	case "boolean":
		return filter.Kind{Type: filter.Boolean}
	case "date":
		return filter.Kind{Type: filter.Date}
	case "datetime":
		return filter.Kind{Type: filter.Datetime}
	case "enum":
		return filter.Kind{Type: filter.Enum, Values: f.enum}
	case "json":
		return filter.Kind{Type: filter.JSON}
	case "ref":
		return filter.Kind{Type: filter.Ref, To: f.To}
	case "refs":
		return filter.Kind{Type: filter.Refs, To: f.To}
	}
	return filter.Kind{Type: filter.Text}
}

// ParseCollections reads collections written as JSON and checks them.
func ParseCollections(raw json.RawMessage) ([]CollectionDef, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var defs []CollectionDef
	d := json.NewDecoder(bytes.NewReader(raw))
	if err := d.Decode(&defs); err != nil {
		return nil, fmt.Errorf("collections: %v: %w", err, api.ErrInvalid)
	}
	return defs, checkCollections(defs)
}

// checkCollections checks a plugin's collections.
func checkCollections(defs []CollectionDef) error {
	seen := map[string]bool{}
	schemes := map[string]bool{}
	for i := range defs {
		if err := defs[i].validate(); err != nil {
			return err
		}
		if seen[defs[i].Name] {
			return fmt.Errorf("collection %s is declared twice: %w", defs[i].Name, api.ErrInvalid)
		}
		seen[defs[i].Name] = true
		if e := defs[i].Entity; e != nil {
			if schemes[e.Scheme] {
				return fmt.Errorf("scheme %s is used twice: %w", e.Scheme, api.ErrInvalid)
			}
			schemes[e.Scheme] = true
		}
	}
	return nil
}

// reservedSchemes are the kernel's own URI schemes, which no collection
// may take.
var reservedSchemes = map[string]bool{"space": true, "user": true, "group": true, "host": true, "plugin": true,
	"row": true, "job": true, "doc": true, "blob": true, "rookery": true, "node": true}

func (d *CollectionDef) validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("collection %s: %s: %w", d.Name, fmt.Sprintf(format, a...), api.ErrInvalid)
	}
	if !validIdent(d.Name, 48) {
		return bad("collection names are letters, digits and _, starting with a letter, at most 48 long")
	}
	switch d.Scope {
	case "", ScopeSpace, ScopeUser, ScopeGlobal:
	default:
		return bad("scope is space, user or global")
	}
	switch d.Kind {
	case "", "regular", "log":
	default:
		return bad("kind is regular or log")
	}
	if d.IsLog() && (d.History || d.Trash || d.Entity != nil) {
		return bad("a log has no history, trash or entity")
	}
	if !d.IsLog() && (d.Retention != nil || d.Partition != "") {
		return bad("retention and partition are for logs")
	}
	if d.Retention != nil && d.Retention.Days < 1 {
		return bad("retention is at least a day")
	}
	if d.Access != nil {
		for _, l := range []string{d.Access.Read, d.Access.Write, d.Access.Delete} {
			if l != "" && level(l) == api.LevelNone {
				return bad("access levels are view, use or manage")
			}
		}
	}
	if len(d.Fields) > 200 {
		return bad("at most 200 fields")
	}
	names := map[string]bool{}
	for i := range d.Fields {
		f := &d.Fields[i]
		if !validIdent(f.Name, 63) || reserved[f.Name] || strings.HasPrefix(f.Name, "_") {
			return bad("field %q: names are letters, digits and _, starting with a letter, and not a system field", f.Name)
		}
		if names[f.Name] {
			return bad("field %s is declared twice", f.Name)
		}
		names[f.Name] = true
		if err := f.check(); err != nil {
			return bad("field %s: %v", f.Name, err)
		}
		if f.Type == "sequence" && d.IsLog() {
			return bad("field %s: a log has seq; it has no sequence fields", f.Name)
		}
	}
	for _, set := range [][][]string{d.Indexes, d.Unique} {
		for _, idx := range set {
			if len(idx) == 0 {
				return bad("an index names fields")
			}
			for _, n := range idx {
				if !names[n] {
					return bad("an index names %s, which is not a field", n)
				}
			}
		}
	}
	if e := d.Entity; e != nil {
		if !filter.ValidScheme(e.Scheme) || reservedSchemes[e.Scheme] {
			return bad("entity scheme %q is not a scheme of its own", e.Scheme)
		}
		if f := d.Field(e.Title); f == nil {
			return bad("entity title %s is not a field", e.Title)
		}
		for _, n := range []string{e.Subtitle, e.Icon, e.Parent, e.Private} {
			if n != "" && d.Field(n) == nil {
				return bad("entity option names %s, which is not a field", n)
			}
		}
	}
	return nil
}

func (f *FieldDef) check() error {
	if _, ok := fieldTypes[f.Type]; !ok {
		return fmt.Errorf("unknown type %q", f.Type)
	}
	switch f.Type {
	case "enum":
		if len(f.Values) == 0 {
			return fmt.Errorf("an enum has values")
		}
		f.enum = f.enum[:0]
		for _, raw := range f.Values {
			var s string
			if json.Unmarshal(raw, &s) != nil {
				var o struct {
					Value string `json:"value"`
				}
				if json.Unmarshal(raw, &o) != nil || o.Value == "" {
					return fmt.Errorf("enum values are strings or {value}")
				}
				s = o.Value
			}
			f.enum = append(f.enum, s)
		}
		for from, tos := range f.Transitions {
			if !contains(f.enum, from) {
				return fmt.Errorf("transition from %s, which is no value", from)
			}
			for _, to := range tos {
				if !contains(f.enum, to) {
					return fmt.Errorf("transition to %s, which is no value", to)
				}
			}
		}
	case "ref", "refs":
		if f.To != "" && !filter.ValidScheme(f.To) {
			return fmt.Errorf("to %q is not a scheme", f.To)
		}
	case "vector":
		if f.Dimensions < 1 || f.Dimensions > 16000 {
			return fmt.Errorf("a vector has 1 to 16000 dimensions")
		}
	case "sequence":
		switch f.Per {
		case "", ScopeSpace, ScopeUser, ScopeGlobal:
		default:
			return fmt.Errorf("per is space, user or global")
		}
	}
	if f.Transitions != nil && f.Type != "enum" {
		return fmt.Errorf("transitions are for enums")
	}
	if f.Search && !contains([]string{"text", "longtext", "richtext", "enum", "path"}, f.Type) {
		return fmt.Errorf("search reads text fields only")
	}
	if f.Pattern != "" {
		re, err := regexp.Compile(f.Pattern)
		if err != nil {
			return fmt.Errorf("pattern: %v", err)
		}
		f.pattern = re
	}
	if len(f.Default) > 0 {
		v, err := decodeJSON(f.Default)
		if err != nil {
			return fmt.Errorf("default: %v", err)
		}
		if _, err := f.normalize(v); err != nil {
			return fmt.Errorf("default: %v", err)
		}
	}
	return nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func decodeJSON(raw []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	err := d.Decode(&v)
	return fromJSON(v), err
}

// fromJSON turns encoding/json's numbers into int64 or float64.
func fromJSON(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case []any:
		for i := range x {
			x[i] = fromJSON(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = fromJSON(x[k])
		}
	}
	return v
}

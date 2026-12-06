package data

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/filter"
)

// Scope is whom a collection's rows belong to.
type Scope string

// Scopes.
const (
	ScopeSpace  Scope = "space"
	ScopeUser   Scope = "user"
	ScopeGlobal Scope = "global"
)

// CollectionDef is a collection of an app.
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
// the rest, which magpie.entities indexes.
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
	Values          []json.RawMessage   `json:"values,omitempty"`     // enum: strings or {value, title, tone}
	To              string              `json:"to,omitempty"`         // ref, refs
	Per             Scope               `json:"per,omitempty"`        // sequence
	Group           string              `json:"group,omitempty"`      // sequence: the field whose value it numbers per
	Collection      string              `json:"collection,omitempty"` // ref: a collection of the same app the value names a row of
	OnDelete        string              `json:"onDelete,omitempty"`   // ref with collection: cascade, setNull or restrict (the default)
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
var Reserved = map[string]bool{"id": true, "space_id": true, "spaceId": true, "user_id": true, "userId": true,
	"created_at": true, "createdAt": true, "updated_at": true, "updatedAt": true, "created_by": true, "createdBy": true,
	"updated_by": true, "updatedBy": true, "rev": true, "deleted_at": true, "deletedAt": true, "seq": true,
	"and": true, "or": true, "not": true}

func ValidIdent(s string, max int) bool {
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

// ValidApp checks an app id: lowercase letters, digits and -,
// starting with a letter, at most 40.
func ValidApp(id string) error {
	ok := id != "" && len(id) <= 40 && id[0] >= 'a' && id[0] <= 'z'
	for _, c := range id {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			ok = false
		}
	}
	if !ok {
		return fmt.Errorf("bad app id %q: lowercase letters, digits and -, starting with a letter: %w", id, api.ErrInvalid)
	}
	return nil
}

// Magpie is the namespace of Magpie's own data, which magpie.data
// never writes.
const Magpie = "magpie"

// Schema is the Postgres schema of an app's collections.
func Schema(app string) string { return "p_" + strings.ReplaceAll(app, "-", "_") }

// IsLog reports whether the collection is a log.
func (d *CollectionDef) IsLog() bool { return d.Kind == "log" }

func (d *CollectionDef) ScopeOf() Scope {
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

func (d *CollectionDef) AccessOf() AccessDef {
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

func Level(s string) api.Level {
	l, _ := api.ParseLevel(s)
	return l
}

// EnumValues is an enum field's values.
func (f *FieldDef) EnumValues() []string { return f.enum }

func (f *FieldDef) Indexed() bool { return bytes.Equal(bytes.TrimSpace(f.Index), []byte("true")) }

func (f *FieldDef) SQLType() string { return fieldTypes[f.Type] }

// kind is the filter's kind of a field.
func (f *FieldDef) Kind() filter.Kind {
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
	return defs, CheckCollections(defs)
}

// checkCollections checks an app's collections.
func CheckCollections(defs []CollectionDef) error {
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
	// A reference names a collection of this app, and takes the scheme of
	// its rows from its entity, or from its own `to`.
	find := func(name string) *CollectionDef {
		for i := range defs {
			if defs[i].Name == name {
				return &defs[i]
			}
		}
		return nil
	}
	for i := range defs {
		for j := range defs[i].Fields {
			f := &defs[i].Fields[j]
			if f.Type != "ref" || f.Collection == "" {
				continue
			}
			t := find(f.Collection)
			if t == nil {
				return fmt.Errorf("field %s refers to collection %s, which this app doesn't declare: %w", f.Name, f.Collection, api.ErrInvalid)
			}
			if t.IsLog() {
				return fmt.Errorf("field %s refers to %s, a log: %w", f.Name, t.Name, api.ErrInvalid)
			}
			if t.Entity != nil {
				if f.To == "" {
					f.To = t.Entity.Scheme
				} else if f.To != t.Entity.Scheme {
					return fmt.Errorf("field %s is to %s, but collection %s has the entity scheme %s: %w", f.Name, f.To, t.Name, t.Entity.Scheme, api.ErrInvalid)
				}
			} else {
				switch {
				case f.To == "":
					return fmt.Errorf("field %s refers to %s, which has no entity: give to, its scheme: %w", f.Name, t.Name, api.ErrInvalid)
				case reservedSchemes[f.To]:
					return fmt.Errorf("field %s is to %s, a scheme of Magpie's own: %w", f.Name, f.To, api.ErrInvalid)
				}
				for k := range defs {
					if defs[k].Entity != nil && defs[k].Entity.Scheme == f.To {
						return fmt.Errorf("field %s is to %s, which collection %s already has: %w", f.Name, f.To, defs[k].Name, api.ErrInvalid)
					}
				}
			}
			if f.Required && f.OnDeleteOf() == "setNull" {
				return fmt.Errorf("field %s is required, so it does not take onDelete setNull: %w", f.Name, api.ErrInvalid)
			}
		}
	}
	return nil
}

// reservedSchemes are the kernel's own URI schemes, which no collection
// may take.
var reservedSchemes = map[string]bool{"space": true, "user": true, "group": true, "host": true, "app": true,
	"row": true, "job": true, "doc": true, "blob": true, "magpie": true, "node": true}

func (d *CollectionDef) validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("collection %s: %s: %w", d.Name, fmt.Sprintf(format, a...), api.ErrInvalid)
	}
	if !ValidIdent(d.Name, 48) {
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
			if l != "" && Level(l) == api.LevelNone {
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
		if !ValidIdent(f.Name, 63) || Reserved[f.Name] || strings.HasPrefix(f.Name, "_") {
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
		if f.Type == "sequence" && f.Group != "" {
			g := d.Field(f.Group)
			if g == nil {
				return bad("field %s: its group %s is not a field", f.Name, f.Group)
			}
			switch g.Type {
			case "sequence", "vector", "bytes", "json", "richtext", "refs":
				return bad("field %s: it numbers per %s, a %s field", f.Name, f.Group, g.Type)
			}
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

// OnDeleteOf is what a reference does when its row is removed for good:
// restrict unless the declaration says otherwise.
func (f *FieldDef) OnDeleteOf() string {
	if f.OnDelete == "" {
		return "restrict"
	}
	return f.OnDelete
}

func (f *FieldDef) check() error {
	if _, ok := fieldTypes[f.Type]; !ok {
		return fmt.Errorf("unknown type %q", f.Type)
	}
	if f.Group != "" && f.Type != "sequence" {
		return fmt.Errorf("group is for a sequence")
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
			if !Contains(f.enum, from) {
				return fmt.Errorf("transition from %s, which is no value", from)
			}
			for _, to := range tos {
				if !Contains(f.enum, to) {
					return fmt.Errorf("transition to %s, which is no value", to)
				}
			}
		}
	case "ref", "refs":
		if f.To != "" && !filter.ValidScheme(f.To) {
			return fmt.Errorf("to %q is not a scheme", f.To)
		}
		if f.Type != "ref" && (f.Collection != "" || f.OnDelete != "") {
			return fmt.Errorf("collection and onDelete are for a ref")
		}
		if f.Collection == "" {
			if f.OnDelete != "" {
				return fmt.Errorf("onDelete needs a collection")
			}
		} else {
			if !ValidIdent(f.Collection, 48) {
				return fmt.Errorf("collection %q is letters, digits and _, starting with a letter, at most 48", f.Collection)
			}
			switch f.OnDelete {
			case "", "cascade", "setNull", "restrict":
			default:
				return fmt.Errorf("onDelete is cascade, setNull or restrict")
			}
		}
	case "vector":
		if f.Dimensions < 1 || f.Dimensions > 16000 {
			return fmt.Errorf("a vector has 1 to 16000 dimensions")
		}
	case "sequence":
		if f.Group != "" && f.Per != "" {
			return fmt.Errorf("a sequence numbers per scope or per group, not both")
		}
		switch f.Per {
		case "", ScopeSpace, ScopeUser, ScopeGlobal:
		default:
			return fmt.Errorf("per is space, user or global")
		}
	}
	if f.Transitions != nil && f.Type != "enum" {
		return fmt.Errorf("transitions are for enums")
	}
	if f.Search && !Contains([]string{"text", "longtext", "richtext", "enum", "path"}, f.Type) {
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
		v, err := DecodeJSON(f.Default)
		if err != nil {
			return fmt.Errorf("default: %v", err)
		}
		if _, err := f.Normalize(v); err != nil {
			return fmt.Errorf("default: %v", err)
		}
	}
	return nil
}

func Contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func DecodeJSON(raw []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	err := d.Decode(&v)
	return FromJSON(v), err
}

// fromJSON turns encoding/json's numbers into int64 or float64.
func FromJSON(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case []any:
		for i := range x {
			x[i] = FromJSON(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = FromJSON(x[k])
		}
	}
	return v
}

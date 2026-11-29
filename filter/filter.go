// Package filter is the structured filter of FILTER.md: it parses and
// validates a where against a collection's fields, matches rows in memory,
// and compiles to SQL with parameters. The same recorded vectors
// (testdata/*.json) check the in-memory matcher here and the SQL on
// Postgres in package data, so the two agree.
//
// A where is given in its JSON shape: maps, lists, strings, numbers,
// booleans and null, as encoding/json decodes them. Typed values (int64,
// time.Time, a [16]byte UUID) are accepted where their field takes them,
// so a filter read from Sparrow's typed Where needs no detour through
// text.
package filter

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// ErrInvalid is wrapped by every error Parse returns.
var ErrInvalid = errors.New("invalid filter")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%s: %w", fmt.Sprintf(format, a...), ErrInvalid)
}

// Type is the type of a field as the filter sees it.
type Type int

// Field types.
const (
	Bytes Type = iota
	Vector
	Text
	Richtext
	Integer
	Number
	Boolean
	Date
	Datetime
	Enum
	JSON
	Ref
	Refs
	UUID
)

var typeNames = [...]string{"bytes", "vector", "text", "richtext", "integer", "number", "boolean", "date",
	"datetime", "enum", "json", "ref", "refs", "id"}

func (t Type) String() string { return typeNames[t] }

// Kind is a field's type with its options.
type Kind struct {
	Type   Type
	Values []string // enum values
	To     string   // the scheme of ref and refs, "" for any
}

// ordered reports whether <, > and ordering make sense.
func (k Kind) ordered() bool {
	switch k.Type {
	case Richtext, JSON, Refs, Boolean, Bytes, Vector:
		return false
	}
	return true
}

// Fields gives the kinds of a collection's fields by their names in rows,
// system fields included.
type Fields interface {
	Kind(field string) (Kind, bool)
}

// Map is Fields from a map.
type Map map[string]Kind

// Kind implements Fields.
func (m Map) Kind(f string) (Kind, bool) { k, ok := m[f]; return k, ok }

// Limits of a filter.
const (
	MaxNodes = 256
	MaxDepth = 16
	MaxList  = 1000
)

// Op is an operator.
type Op int

// Operators.
const (
	Eq Op = iota
	Ne
	In
	Nin
	Lt
	Lte
	Gt
	Gte
	Contains
)

var opNames = map[string]Op{"eq": Eq, "ne": Ne, "in": In, "nin": Nin, "lt": Lt, "lte": Lte, "gt": Gt, "gte": Gte,
	"contains": Contains}

// Node is a node of a validated filter: And, Or, Not or Cmp.
type Node struct {
	And  []Node // set for an and (empty: matches everything)
	Or   []Node // set for an or (empty: matches nothing)
	Not  *Node
	Cmp  *Cmp
	kind int // 0 and, 1 or, 2 not, 3 cmp
}

// IsAnd, IsOr, IsNot and IsCmp tell the node's kind.
func (n Node) IsAnd() bool { return n.kind == 0 }
func (n Node) IsOr() bool  { return n.kind == 1 }
func (n Node) IsNot() bool { return n.kind == 2 }
func (n Node) IsCmp() bool { return n.kind == 3 }

// Cmp is a condition on one field.
type Cmp struct {
	Field string
	Kind  Kind
	Op    Op
	One   Value   // eq, ne, lt, lte, gt, gte; contains as a TextList
	Many  []Value // in, nin
}

// Filter is a parsed, validated where.
type Filter struct{ root Node }

// All matches every row.
func All() *Filter { return &Filter{root: Node{kind: 0}} }

// Root is the validated tree, for compilers.
func (f *Filter) Root() Node { return f.root }

// Parse reads a where against fields. A nil where matches everything.
func Parse(fields Fields, where any) (*Filter, error) {
	if where == nil {
		return All(), nil
	}
	count := 0
	n, err := parseNode(fields, where, 0, &count)
	if err != nil {
		return nil, err
	}
	return &Filter{root: n}, nil
}

// ParseJSON is Parse of a where in JSON text.
func ParseJSON(fields Fields, where []byte) (*Filter, error) {
	var v any
	d := json.NewDecoder(strings.NewReader(string(where)))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		return nil, invalid("where is not JSON: %v", err)
	}
	return Parse(fields, v)
}

func parseNode(fields Fields, v any, depth int, count *int) (Node, error) {
	if depth > MaxDepth {
		return Node{}, invalid("where is nested too deeply")
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return Node{}, invalid("where must be an object")
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var nodes []Node
	for _, key := range keys {
		val := obj[key]
		*count++
		if *count > MaxNodes {
			return Node{}, invalid("where is too large")
		}
		switch key {
		case "and", "or":
			items, ok := val.([]any)
			if !ok {
				return Node{}, invalid("%s takes a list", key)
			}
			parsed := make([]Node, 0, len(items))
			for _, it := range items {
				n, err := parseNode(fields, it, depth+1, count)
				if err != nil {
					return Node{}, err
				}
				parsed = append(parsed, n)
			}
			if key == "and" {
				nodes = append(nodes, Node{kind: 0, And: parsed})
			} else {
				nodes = append(nodes, Node{kind: 1, Or: parsed})
			}
		case "not":
			n, err := parseNode(fields, val, depth+1, count)
			if err != nil {
				return Node{}, err
			}
			nodes = append(nodes, Node{kind: 2, Not: &n})
		default:
			kind, ok := fields.Kind(key)
			if !ok {
				return Node{}, invalid("unknown field %s in where", key)
			}
			if ops, ok := val.(map[string]any); ok {
				if len(ops) == 0 {
					return Node{}, invalid("%s: empty operator object", key)
				}
				names := make([]string, 0, len(ops))
				for op := range ops {
					names = append(names, op)
				}
				sort.Strings(names)
				for _, op := range names {
					c, err := parseCmp(key, kind, op, ops[op])
					if err != nil {
						return Node{}, err
					}
					nodes = append(nodes, Node{kind: 3, Cmp: c})
				}
			} else {
				c, err := parseCmp(key, kind, "eq", val)
				if err != nil {
					return Node{}, err
				}
				nodes = append(nodes, Node{kind: 3, Cmp: c})
			}
		}
	}
	if len(nodes) == 1 {
		return nodes[0], nil
	}
	return Node{kind: 0, And: nodes}, nil
}

func parseCmp(field string, kind Kind, opName string, v any) (*Cmp, error) {
	fail := func(format string, a ...any) error { return invalid("%s: %s", field, fmt.Sprintf(format, a...)) }
	op, ok := opNames[opName]
	if !ok {
		return nil, fail("unknown operator %s", opName)
	}
	nullTest := (op == Eq || op == Ne) && v == nil
	if (kind.Type == Bytes || kind.Type == Vector) && !nullTest {
		return nil, fail("only eq/ne null is supported for bytes and vector")
	}
	c := &Cmp{Field: field, Kind: kind, Op: op}
	switch op {
	case Eq, Ne:
		if kind.Type == Refs {
			return nil, fail("use contains on a refs field")
		}
		if _, isList := v.([]any); isList && kind.Type != JSON {
			return nil, fail("a list needs the in operator")
		}
		b, err := Bind(kind, v)
		if err != nil {
			return nil, fail("%v", err)
		}
		c.One = b
	case In, Nin:
		if kind.Type == Refs || kind.Type == JSON || kind.Type == Richtext {
			return nil, fail("in does not apply to %s fields", kind.Type)
		}
		items, ok := v.([]any)
		if !ok {
			return nil, fail("in takes a list")
		}
		if len(items) > MaxList {
			return nil, fail("at most %d values", MaxList)
		}
		c.Many = make([]Value, 0, len(items))
		for _, it := range items {
			b, err := Bind(kind, it)
			if err != nil {
				return nil, fail("%v", err)
			}
			c.Many = append(c.Many, b)
		}
	case Lt, Lte, Gt, Gte:
		if !kind.ordered() {
			return nil, fail("cannot compare %s fields", kind.Type)
		}
		if v == nil {
			return nil, fail("cannot compare with null")
		}
		b, err := Bind(kind, v)
		if err != nil {
			return nil, fail("%v", err)
		}
		c.One = b
	case Contains:
		if kind.Type != Refs {
			return nil, fail("contains applies to refs fields")
		}
		var items []any
		if l, ok := v.([]any); ok {
			items = l
		} else {
			items = []any{v}
		}
		out := make([]string, 0, len(items))
		for _, it := range items {
			s, ok := it.(string)
			if !ok {
				return nil, fail("contains takes a reference or a list of them")
			}
			r, err := NormalizeRef(s, kind.To)
			if err != nil {
				return nil, fail("%v", err)
			}
			out = append(out, r)
		}
		c.One = Value{Kind: TextListValue, Texts: out}
	}
	return c, nil
}

// ---- in memory

// Match reports whether a row, in the JSON shape rows are written in
// (times as RFC 3339 text, ids as text), matches. A missing field is null.
func (f *Filter) Match(row map[string]any) bool { return eval(f.root, row) }

func eval(n Node, row map[string]any) bool {
	switch n.kind {
	case 0:
		for _, c := range n.And {
			if !eval(c, row) {
				return false
			}
		}
		return true
	case 1:
		for _, c := range n.Or {
			if eval(c, row) {
				return true
			}
		}
		return false
	case 2:
		return !eval(*n.Not, row)
	}
	return evalCmp(n.Cmp, row[n.Cmp.Field])
}

func evalCmp(c *Cmp, v any) bool {
	switch c.Op {
	case Eq:
		if c.One.IsNull() {
			return v == nil
		}
		return v != nil && equal(c.Kind, v, c.One)
	case Ne:
		if c.One.IsNull() {
			return v != nil
		}
		return v == nil || !equal(c.Kind, v, c.One)
	case In:
		return inList(c.Kind, v, c.Many)
	case Nin:
		return !inList(c.Kind, v, c.Many)
	case Lt, Lte, Gt, Gte:
		if v == nil {
			return false
		}
		o, ok := compare(c.Kind, v, c.One)
		if !ok {
			return false
		}
		switch c.Op {
		case Lt:
			return o < 0
		case Lte:
			return o <= 0
		case Gt:
			return o > 0
		}
		return o >= 0
	case Contains:
		have, ok := v.([]any)
		if !ok {
			return false
		}
		for _, w := range c.One.Texts {
			found := false
			for _, h := range have {
				if s, ok := h.(string); ok && s == w {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	return false
}

func inList(k Kind, v any, items []Value) bool {
	for _, b := range items {
		if b.IsNull() {
			if v == nil {
				return true
			}
		} else if v != nil && equal(k, v, b) {
			return true
		}
	}
	return false
}

func equal(k Kind, v any, b Value) bool {
	if (k.Type == JSON || k.Type == Richtext) && b.Kind == JSONValue {
		return JSONEqual(v, b.JSON)
	}
	o, ok := compare(k, v, b)
	return ok && o == 0
}

func cmp[T int | int64 | float64 | string](a, b T) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// compare orders a row value against a parameter; text by code point.
func compare(k Kind, v any, b Value) (int, bool) {
	switch b.Kind {
	case TextValue:
		s, ok := v.(string)
		if !ok {
			return 0, false
		}
		return cmp(s, b.Text), true
	case IntValue:
		f, ok := number(v)
		if !ok {
			return 0, false
		}
		return cmp(f, float64(b.Int)), true
	case FloatValue:
		f, ok := number(v)
		if !ok || math.IsNaN(f) || math.IsNaN(b.Float) {
			return 0, false
		}
		return cmp(f, b.Float), true
	case BoolValue:
		x, ok := v.(bool)
		if !ok {
			return 0, false
		}
		if x == b.Bool {
			return 0, true
		}
		if !x {
			return -1, true
		}
		return 1, true
	case DateValue:
		s, ok := v.(string)
		if !ok {
			return 0, false
		}
		d, err := time.Parse("2006-01-02", s)
		if err != nil {
			return 0, false
		}
		return d.Compare(b.Time), true
	case TimeValue:
		t, ok := rowTime(v)
		if !ok {
			return 0, false
		}
		return t.Compare(b.Time), true
	case UUIDValue:
		id, ok := rowUUID(v)
		if !ok {
			return 0, false
		}
		return strings.Compare(string(id[:]), string(b.UUID[:])), true
	case JSONValue:
		if (k.Type == JSON || k.Type == Richtext) && JSONEqual(v, b.JSON) {
			return 0, true
		}
	}
	return 0, false
}

func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func rowTime(v any) (time.Time, bool) {
	switch x := v.(type) {
	case time.Time:
		return x, true
	case string:
		t, err := ParseDatetime(x)
		return t, err == nil
	}
	return time.Time{}, false
}

func rowUUID(v any) ([16]byte, bool) {
	switch x := v.(type) {
	case [16]byte:
		return x, true
	case string:
		return ParseUUID(x)
	}
	return [16]byte{}, false
}

// JSONEqual is equality as jsonb has it: numbers by value, object key
// order ignored.
func JSONEqual(a, b any) bool {
	if fa, ok := number(a); ok {
		fb, ok := number(b)
		return ok && fa == fb
	}
	switch x := a.(type) {
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !JSONEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, p := range x {
			q, ok := y[k]
			if !ok || !JSONEqual(p, q) {
				return false
			}
		}
		return true
	}
	if _, ok := number(b); ok {
		return false
	}
	return a == b
}

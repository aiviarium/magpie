package filter

import "strings"

// Compiler turns a filter into a SQL condition. Column gives the SQL of a
// field's column; Param adds a parameter for a value of a field's kind
// and returns its placeholder, cast as its column needs.
type Compiler struct {
	Column func(field string) string
	Param  func(k Kind, v Value) string
}

// SQL is the filter as a condition that is never NULL: evaluation is
// two-valued, as in memory.
func (c Compiler) SQL(f *Filter) string {
	var b strings.Builder
	c.node(&b, f.root)
	return b.String()
}

func (c Compiler) node(b *strings.Builder, n Node) {
	switch {
	case n.IsAnd(), n.IsOr():
		items, join, empty := n.And, " AND ", "TRUE"
		if n.IsOr() {
			items, join, empty = n.Or, " OR ", "FALSE"
		}
		if len(items) == 0 {
			b.WriteString(empty)
			return
		}
		b.WriteByte('(')
		for i, it := range items {
			if i > 0 {
				b.WriteString(join)
			}
			c.node(b, it)
		}
		b.WriteByte(')')
	case n.IsNot():
		b.WriteString("NOT ")
		c.node(b, *n.Not)
	default:
		c.cmp(b, n.Cmp)
	}
}

func (c Compiler) cmp(b *strings.Builder, x *Cmp) {
	col := c.Column(x.Field)
	text := x.Kind.Type == Text || x.Kind.Type == Enum || x.Kind.Type == Ref
	switch x.Op {
	case Eq:
		if x.One.IsNull() {
			b.WriteString(col + " IS NULL")
			return
		}
		b.WriteString("COALESCE(" + col + " = " + c.Param(x.Kind, x.One) + ", FALSE)")
	case Ne:
		if x.One.IsNull() {
			b.WriteString(col + " IS NOT NULL")
			return
		}
		b.WriteString(col + " IS DISTINCT FROM " + c.Param(x.Kind, x.One))
	case In, Nin:
		if x.Op == Nin {
			b.WriteString("NOT ")
		}
		b.WriteString(c.in(col, x))
	case Lt, Lte, Gt, Gte:
		op := map[Op]string{Lt: " < ", Lte: " <= ", Gt: " > ", Gte: " >= "}[x.Op]
		lhs := col
		p := c.Param(x.Kind, x.One)
		if text {
			lhs += ` COLLATE "C"`
			p += ` COLLATE "C"`
		}
		b.WriteString("COALESCE(" + lhs + op + p + ", FALSE)")
	case Contains:
		b.WriteString("COALESCE(" + col + " @> " + c.Param(x.Kind, x.One) + ", FALSE)")
	}
}

func (c Compiler) in(col string, x *Cmp) string {
	var parts []string
	null := false
	var vals []string
	for _, v := range x.Many {
		if v.IsNull() {
			null = true
			continue
		}
		vals = append(vals, c.Param(x.Kind, v))
	}
	if len(vals) > 0 {
		parts = append(parts, "COALESCE("+col+" IN ("+strings.Join(vals, ", ")+"), FALSE)")
	}
	if null {
		parts = append(parts, col+" IS NULL")
	}
	if len(parts) == 0 {
		return "FALSE"
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

package data

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"
)

// indexSpec is an index a definition implies. Its name hashes what it is,
// so a changed index has a new name and a diff is a set difference.
type indexSpec struct {
	name, create string
}

func scopeCols(s Scope) []string {
	switch s {
	case ScopeSpace:
		return []string{"space_id"}
	case ScopeUser:
		return []string{"user_id"}
	}
	return nil
}

func (c *Collection) spec(unique bool, method string, cols []string, partial bool) indexSpec {
	body := fmt.Sprintf("%v|%s|%s|%v", unique, method, strings.Join(cols, ","), partial)
	h := sha256.Sum256([]byte(body))
	name := c.Def.Name + "__" + hex.EncodeToString(h[:5])
	u, where := "", ""
	if unique {
		u = "UNIQUE "
	}
	if partial && !c.Def.IsLog() {
		where = " WHERE deleted_at IS NULL"
	}
	return indexSpec{name, fmt.Sprintf("CREATE %sINDEX IF NOT EXISTS %s ON %s USING %s (%s)%s", u, quote(name), c.Table,
		method, strings.Join(cols, ", "), where)}
}

func (c *Collection) indexSpecs() []indexSpec {
	d := &c.Def
	scope := scopeCols(d.scope())
	var out []indexSpec
	with := func(cols ...string) []string { return append(append([]string{}, scope...), cols...) }
	for i := range d.Fields {
		f := &d.Fields[i]
		col := quote(f.Name)
		switch {
		case f.Type == "refs":
			out = append(out, c.spec(false, "gin", []string{col}, false))
		case f.Type == "ref":
			out = append(out, c.spec(false, "btree", with(col), false))
		case f.Type == "sequence":
			per := f.Per
			if per == "" {
				per = d.scope()
			}
			out = append(out, c.spec(true, "btree", append(scopeCols(per), col), false))
		case f.indexed():
			out = append(out, c.spec(false, "btree", with(col), false))
		}
		if f.Unique && f.Type != "sequence" {
			if f.CaseInsensitive {
				col = "lower(" + col + ")"
			}
			out = append(out, c.spec(true, "btree", with(col), true))
		}
	}
	for _, idx := range d.Indexes {
		cols := make([]string, len(idx))
		for i, n := range idx {
			cols[i] = quote(n)
		}
		out = append(out, c.spec(false, "btree", with(cols...), false))
	}
	for _, idx := range d.Unique {
		cols := make([]string, len(idx))
		for i, n := range idx {
			cols[i] = quote(n)
		}
		out = append(out, c.spec(true, "btree", with(cols...), true))
	}
	seen := map[string]bool{}
	dedup := out[:0]
	for _, s := range out {
		if !seen[s.name] {
			seen[s.name] = true
			dedup = append(dedup, s)
		}
	}
	return dedup
}

func columnSQL(f *FieldDef) string { return quote(f.Name) + " " + f.sqlType() }

func (c *Collection) seqName() string {
	return quote(c.schema) + "." + quote(c.Def.Name+"__seq")
}

// createSQL makes a collection's table and its indexes.
func (c *Collection) createSQL() []string {
	var cols []string
	var out []string
	if c.Def.IsLog() {
		out = append(out, "CREATE SEQUENCE "+c.seqName())
		cols = []string{"seq bigint NOT NULL DEFAULT nextval('" + strings.ReplaceAll(c.seqName(), "'", "''") + "') PRIMARY KEY",
			"id uuid NOT NULL UNIQUE", "space_id uuid", "user_id uuid", "created_at timestamptz NOT NULL DEFAULT now()",
			"created_by text NOT NULL DEFAULT ''"}
	} else {
		cols = []string{"id uuid PRIMARY KEY", "space_id uuid", "user_id uuid", "created_at timestamptz NOT NULL DEFAULT now()",
			"updated_at timestamptz NOT NULL DEFAULT now()", "created_by text NOT NULL DEFAULT ''",
			"updated_by text NOT NULL DEFAULT ''", "rev bigint NOT NULL DEFAULT 1", "deleted_at timestamptz", "_search tsvector"}
	}
	for i := range c.Def.Fields {
		cols = append(cols, columnSQL(&c.Def.Fields[i]))
	}
	out = append(out, fmt.Sprintf("CREATE TABLE %s (%s)", c.Table, strings.Join(cols, ", ")))
	if s := scopeCols(c.Def.scope()); s != nil {
		order := "id"
		if c.Def.IsLog() {
			order = "seq"
		}
		out = append(out, fmt.Sprintf("CREATE INDEX %s ON %s (%s, %s)", quote(c.Def.Name+"__scope"), c.Table, s[0], order))
	}
	if !c.Def.IsLog() {
		out = append(out, fmt.Sprintf("CREATE INDEX %s ON %s USING gin (_search)", quote(c.Def.Name+"__search"), c.Table))
	} else {
		out = append(out, fmt.Sprintf("CREATE INDEX %s ON %s (created_at)", quote(c.Def.Name+"__at"), c.Table))
	}
	for _, s := range c.indexSpecs() {
		out = append(out, s.create)
	}
	return out
}

// alterPlan is what applying a definition does to one existing collection.
type alterPlan struct {
	addFields     []FieldDef
	createIndexes []indexSpec
	dropIndexes   []string
	reindexSearch bool
	notes         []string
}

// Difference is a change of a collection's definition that applying a
// definition cannot make by itself: it needs a step (Alter).
type Difference struct {
	Collection  string
	Field       string
	Description string
}

func (d Difference) String() string {
	if d.Field != "" {
		return fmt.Sprintf("%s.%s %s", d.Collection, d.Field, d.Description)
	}
	return d.Collection + " " + d.Description
}

// diff is the additive change from old to new, or every difference that
// is not additive.
func diff(old, nw *Collection) (alterPlan, []Difference) {
	o, n := &old.Def, &nw.Def
	var diffs []Difference
	var plan alterPlan
	d := func(field, desc string) { diffs = append(diffs, Difference{n.Name, field, desc}) }
	if o.scope() != n.scope() {
		d("", fmt.Sprintf("scope changed from %s to %s", o.scope(), n.scope()))
	}
	switch {
	case o.Entity != nil && n.Entity == nil:
		d("", "is no longer an entity collection")
	case o.Entity != nil && n.Entity != nil && o.Entity.Scheme != n.Entity.Scheme:
		d("", fmt.Sprintf("entity scheme changed from %s to %s", o.Entity.Scheme, n.Entity.Scheme))
	}
	if o.IsLog() != n.IsLog() {
		d("", "kind changed; a collection is regular or a log for good")
	}
	if o.Trash && !n.Trash {
		d("", "trash was turned off; empty it with a purgeTrash step in migrateData first")
	}
	for i := range o.Fields {
		of := &o.Fields[i]
		nf := n.Field(of.Name)
		if nf == nil {
			d(of.Name, "was removed; drop it with a dropField step in migrateData")
			continue
		}
		switch {
		case of.Type != nf.Type:
			d(of.Name, fmt.Sprintf("type changed from %s to %s; add a field of the new type and copy the values in migrateData", of.Type, nf.Type))
		case of.Type == "enum":
			var removed []string
			for _, v := range of.enum {
				if !contains(nf.enum, v) {
					removed = append(removed, v)
				}
			}
			if len(removed) > 0 {
				d(of.Name, fmt.Sprintf("enum values were removed (%s); migrate the rows first", strings.Join(removed, ", ")))
			}
		case of.Type == "vector" && of.Dimensions != nf.Dimensions:
			d(of.Name, "vector dimensions changed; migrate the rows first")
		case (of.Type == "ref" || of.Type == "refs") && of.To != nf.To:
			d(of.Name, fmt.Sprintf("reference target changed from %q to %q", of.To, nf.To))
		case of.Type == "sequence" && seqPer(of, o) != seqPer(nf, n):
			d(of.Name, "sequence scope changed")
		}
		if of.Search != nf.Search {
			plan.reindexSearch = true
			plan.notes = append(plan.notes, "search on "+of.Name+" changed")
		}
	}
	for i := range n.Fields {
		nf := n.Fields[i]
		if o.Field(nf.Name) == nil {
			if nf.Type == "sequence" {
				d(nf.Name, "a sequence field cannot be added to existing rows")
				continue
			}
			plan.notes = append(plan.notes, "add field "+nf.Name)
			plan.reindexSearch = plan.reindexSearch || nf.Search
			plan.addFields = append(plan.addFields, nf)
		}
	}
	if len(diffs) > 0 {
		return plan, diffs
	}
	oldIdx, newIdx := old.indexSpecs(), nw.indexSpecs()
	has := func(l []indexSpec, name string) bool {
		for _, s := range l {
			if s.name == name {
				return true
			}
		}
		return false
	}
	for _, s := range oldIdx {
		if !has(newIdx, s.name) {
			plan.notes = append(plan.notes, "drop index "+s.name)
			plan.dropIndexes = append(plan.dropIndexes, s.name)
		}
	}
	for _, s := range newIdx {
		if !has(oldIdx, s.name) {
			plan.notes = append(plan.notes, "create index "+s.name)
			plan.createIndexes = append(plan.createIndexes, s)
		}
	}
	return plan, nil
}

func seqPer(f *FieldDef, d *CollectionDef) Scope {
	if f.Per != "" {
		return f.Per
	}
	return d.scope()
}

// sameDefs reports whether two declarations are the same.
func sameDefs(a, b []CollectionDef) bool { return reflect.DeepEqual(strip(a), strip(b)) }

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

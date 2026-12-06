package data

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aiviarium/magpie/data"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/filter"
	"github.com/aiviarium/magpie/internal/dyn"
	"github.com/aiviarium/magpie/pg/dbtx"
)

// columns is the select list of a collection's rows.
func (c *Collection) columns(alias string) string {
	p := ""
	if alias != "" {
		p = alias + "."
	}
	var cols []string
	if c.Def.IsLog() {
		cols = []string{p + "id", "0::bigint", p + "space_id", p + "user_id", p + "seq", p + "created_at", p + "created_by",
			"NULL::timestamptz", "''::text", "NULL::timestamptz"}
	} else {
		cols = []string{p + "id", p + "rev", p + "space_id", p + "user_id", "0::bigint", p + "created_at", p + "created_by",
			p + "updated_at", p + "updated_by", p + "deleted_at"}
	}
	for i := range c.Def.Fields {
		cols = append(cols, selectSQL(&c.Def.Fields[i], alias))
	}
	return strings.Join(cols, ", ")
}

// scan reads rows selected with columns.
func (c *Collection) scan(rows pgx.Rows) ([]data.Row, error) {
	defer rows.Close()
	var out []data.Row
	for rows.Next() {
		vs, err := rows.Values()
		if err != nil {
			return nil, err
		}
		r, err := c.rowOf(vs)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (c *Collection) rowOf(vs []any) (data.Row, error) {
	var r data.Row
	r.ID = vs[0].([16]byte)
	r.Rev = uint64(vs[1].(int64))
	if x, ok := vs[2].([16]byte); ok {
		r.Space = &x
	}
	if x, ok := vs[3].([16]byte); ok {
		r.User = &x
	}
	if c.Def.IsLog() {
		r.Seq = uint64(vs[4].(int64))
	}
	r.CreatedAt = vs[5].(time.Time).UTC()
	r.CreatedBy, _ = vs[6].(string)
	if x, ok := vs[7].(time.Time); ok {
		x = x.UTC()
		r.UpdatedAt = &x
	}
	r.UpdatedBy, _ = vs[8].(string)
	if x, ok := vs[9].(time.Time); ok {
		x = x.UTC()
		r.DeletedAt = &x
	}
	r.Values = api.Values{}
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		v, err := valueOut(f, vs[10+i])
		if err != nil {
			return r, err
		}
		r.Values[f.Name] = v
	}
	return r, nil
}

// prepare finds the collection of a query and who reads it.
func (d *Data) prepare(ctx context.Context, a api.Actor, ref data.Ref) (*Collection, who, error) {
	if err := data.ValidApp(ref.Namespace); err != nil && ref.Namespace != data.Magpie {
		return nil, who{}, err
	}
	c, err := d.Collection(ctx, ref.Namespace, ref.Name)
	if err != nil {
		return nil, who{}, err
	}
	w, err := d.resolve(ctx, a, ref.Namespace)
	if err != nil {
		return nil, who{}, err
	}
	if err := d.checkCollection(c, w); err != nil {
		return nil, who{}, err
	}
	return c, w, nil
}

// where builds the conditions of a query: scope, trash, filter and
// search.
func (d *Data) where(ctx context.Context, c *Collection, w who, q *data.Query, a *args, alias string) (string, error) {
	scope, err := d.scopeSQL(ctx, c, w, q.Spaces, data.Level(c.Def.AccessOf().Read), a, alias)
	if err != nil {
		return "", err
	}
	conds := []string{scope}
	if !c.Def.IsLog() {
		del := c.column("deletedAt", alias)
		if q.Trashed {
			if !c.Def.Trash {
				return "", fmt.Errorf("%s has no trash: %w", q.Collection, api.ErrInvalid)
			}
			conds = append(conds, del+" IS NOT NULL")
		} else {
			conds = append(conds, del+" IS NULL")
		}
	}
	if q.Where != nil {
		f, err := filter.Parse(c, q.Where)
		if err != nil {
			return "", fmt.Errorf("%v: %w", err, api.ErrInvalid)
		}
		conds = append(conds, c.compiler(a, alias).SQL(f))
	}
	if q.Search != "" {
		if c.Def.IsLog() {
			return "", fmt.Errorf("a log has no search: %w", api.ErrInvalid)
		}
		conds = append(conds, c.column("_search", alias)+" @@ websearch_to_tsquery('simple', "+a.add(q.Search)+")")
	}
	return strings.Join(conds, " AND "), nil
}

func (c *Collection) orderable(field string) error {
	k, ok := c.Kind(field)
	if !ok {
		return fmt.Errorf("unknown field %s in orderBy: %w", field, api.ErrInvalid)
	}
	switch k.Type {
	case filter.JSON, filter.Richtext, filter.Refs, filter.Bytes, filter.Vector:
		return fmt.Errorf("cannot order by %s, a %s field: %w", field, k.Type, api.ErrInvalid)
	}
	return nil
}

func (c *Collection) orderSQL(q *data.Query, a *args) (string, error) {
	var parts []string
	for _, o := range q.OrderBy {
		if err := c.orderable(o.Field); err != nil {
			return "", err
		}
		dir := " ASC"
		if o.Descending {
			dir = " DESC"
		}
		parts = append(parts, c.column(o.Field, "")+dir)
	}
	if len(q.OrderBy) == 0 && q.Search != "" {
		parts = append(parts, "ts_rank(_search, websearch_to_tsquery('simple', "+a.add(q.Search)+")) DESC")
	}
	if c.Def.IsLog() {
		parts = append(parts, "seq")
	} else {
		parts = append(parts, "id")
	}
	return strings.Join(parts, ", "), nil
}

func limitOf(n int) int {
	if n <= 0 {
		return data.DefaultLimit
	}
	return min(n, data.MaxLimit)
}

func offsetOf(after string) (int, error) {
	if after == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(after)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("the cursor %q is not one of this query's: %w", after, api.ErrInvalid)
	}
	return n, nil
}

// Find returns a page of the rows the actor may read that match.
func (d *Data) Find(ctx context.Context, a api.Actor, q data.Query) (data.Page, error) {
	c, w, err := d.prepare(ctx, a, q.Collection)
	if err != nil {
		return data.Page{}, err
	}
	return d.find(ctx, c, w, q)
}

func (d *Data) find(ctx context.Context, c *Collection, w who, q data.Query) (data.Page, error) {
	var a args
	cond, err := d.where(ctx, c, w, &q, &a, "")
	if err != nil {
		return data.Page{}, err
	}
	order, err := c.orderSQL(&q, &a)
	if err != nil {
		return data.Page{}, err
	}
	for _, s := range q.Select {
		if c.Def.Field(s) == nil {
			return data.Page{}, fmt.Errorf("unknown field %s in select: %w", s, api.ErrInvalid)
		}
	}
	limit := limitOf(q.Limit)
	off, err := offsetOf(q.After)
	if err != nil {
		return data.Page{}, err
	}
	rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s LIMIT %d OFFSET %d",
		c.columns(""), c.Table, cond, order, limit+1, off), a...)
	if err != nil {
		return data.Page{}, queryErr(err)
	}
	rs, err := c.scan(rows)
	if err != nil {
		return data.Page{}, err
	}
	p := data.Page{Rows: rs}
	if len(rs) > limit {
		p.Rows = rs[:limit]
		p.Next = strconv.Itoa(off + limit)
	}
	if len(q.Include) > 0 {
		if p.Included, err = d.include(ctx, c, w, p.Rows, q.Include); err != nil {
			return data.Page{}, err
		}
	}
	if len(q.Select) > 0 {
		for i := range p.Rows {
			vs := api.Values{}
			for _, s := range q.Select {
				vs[s] = p.Rows[i].Values[s]
			}
			p.Rows[i].Values = vs
		}
	}
	return p, nil
}

// include fetches the rows that reference fields point at, from the
// entity collections of their schemes, as far as the caller may read
// them.
func (d *Data) include(ctx context.Context, c *Collection, w who, rows []data.Row, fields []string) ([]data.Included, error) {
	var out []data.Included
	seen := map[string]bool{}
	for _, name := range fields {
		f := c.Def.Field(name)
		if f == nil || (f.Type != "ref" && f.Type != "refs") {
			return nil, fmt.Errorf("include names %s, which is no reference field: %w", name, api.ErrInvalid)
		}
		byScheme := map[string][][16]byte{}
		for _, r := range rows {
			var refs []string
			switch x := r.Values[name].(type) {
			case string:
				refs = []string{x}
			case []any:
				for _, e := range x {
					if s, ok := e.(string); ok {
						refs = append(refs, s)
					}
				}
			}
			for _, ref := range refs {
				scheme, id, err := filter.ParseReference(ref)
				if err != nil {
					continue
				}
				uid, ok := filter.ParseUUID(id)
				if !ok || seen[ref] {
					continue
				}
				seen[ref] = true
				byScheme[scheme] = append(byScheme[scheme], uid)
			}
		}
		for scheme, ids := range byScheme {
			tc := d.byScheme(scheme)
			if tc == nil {
				continue
			}
			if len(ids) > data.MaxInclude {
				ids = ids[:data.MaxInclude]
			}
			// An app's node holds every row of its own namespace only.
			if w.own && !api.IsNodeOf(w.Principal, tc.App) {
				continue
			}
			tw := w
			if tc.Def.AccessOf().Admin && !tw.admin {
				continue
			}
			got, err := d.byIDs(ctx, tc, tw, ids, false)
			if err != nil {
				return nil, err
			}
			for _, r := range got {
				out = append(out, data.Included{Collection: data.Ref{Namespace: tc.App, Name: tc.Def.Name}, Row: r})
			}
		}
	}
	return out, nil
}

func (d *Data) byIDs(ctx context.Context, c *Collection, w who, ids [][16]byte, trashed bool) ([]data.Row, error) {
	var a args
	scope, err := d.scopeSQL(ctx, c, w, nil, data.Level(c.Def.AccessOf().Read), &a, "")
	if err != nil {
		return nil, err
	}
	cond := scope + " AND id = ANY(" + a.add(ids) + "::uuid[])"
	if !c.Def.IsLog() && !trashed {
		cond += " AND deleted_at IS NULL"
	}
	order := "id"
	if c.Def.IsLog() {
		order = "seq"
	}
	rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s", c.columns(""), c.Table, cond, order), a...)
	if err != nil {
		return nil, err
	}
	return c.scan(rows)
}

// Get returns rows by id, leaving out those the actor may not read.
func (d *Data) Get(ctx context.Context, a api.Actor, ref data.Ref, ids [][16]byte, trashed bool) ([]data.Row, error) {
	if len(ids) > data.MaxIDs {
		return nil, fmt.Errorf("at most %d ids: %w", data.MaxIDs, api.ErrInvalid)
	}
	c, w, err := d.prepare(ctx, a, ref)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rs, err := d.byIDs(ctx, c, w, ids, trashed)
	if err != nil {
		return nil, err
	}
	// In the order asked for.
	byID := map[[16]byte]data.Row{}
	for _, r := range rs {
		byID[r.ID] = r
	}
	out := make([]data.Row, 0, len(rs))
	for _, id := range ids {
		if r, ok := byID[id]; ok {
			out = append(out, r)
			delete(byID, id)
		}
	}
	return out, nil
}

// Count counts the rows the actor may read that match.
func (d *Data) Count(ctx context.Context, a api.Actor, q data.Query) (uint64, error) {
	c, w, err := d.prepare(ctx, a, q.Collection)
	if err != nil {
		return 0, err
	}
	var ar args
	cond, err := d.where(ctx, c, w, &q, &ar, "")
	if err != nil {
		return 0, err
	}
	var n int64
	err = dbtx.On(ctx, d.o.Pool).QueryRow(ctx, "SELECT count(*) FROM "+c.Table+" WHERE "+cond, ar...).Scan(&n)
	return uint64(n), queryErr(err)
}

// Aggregate computes counts, sums, averages and extremes by group.
func (d *Data) Aggregate(ctx context.Context, a api.Actor, q data.Aggregate) ([]data.Group, error) {
	c, w, err := d.prepare(ctx, a, q.Collection)
	if err != nil {
		return nil, err
	}
	if len(q.Measures) == 0 || len(q.Measures) > 20 || len(q.GroupBy) > 5 {
		return nil, fmt.Errorf("an aggregate has 1 to 20 measures and up to 5 group fields: %w", api.ErrInvalid)
	}
	var ar args
	alias := ""
	var jc *Collection
	if q.Join != nil {
		if jc, err = d.Collection(ctx, c.App, q.Join.Collection); err != nil {
			return nil, err
		}
		if err := checkJoin(c, jc, q.Join); err != nil {
			return nil, err
		}
		alias = "r"
	}
	cond, err := d.where(ctx, c, w, &data.Query{Collection: q.Collection, Spaces: q.Spaces, Where: q.Where}, &ar, alias)
	if err != nil {
		return nil, err
	}
	from := c.Table
	if q.Join != nil {
		jwhere, err := d.where(ctx, jc, w, &data.Query{Collection: data.Ref{Namespace: c.App, Name: jc.Def.Name}, Spaces: q.Spaces, Where: q.Join.Where}, &ar, "j")
		if err != nil {
			return nil, err
		}
		conds := []string{cond, jwhere}
		for _, ag := range q.Join.Against {
			conds = append(conds, c.column(ag.Field, "r")+" "+sqlOp(ag.Op)+" "+jc.column(ag.Joined, "j"))
		}
		cond = strings.Join(conds, " AND ")
		from = c.Table + " r JOIN " + jc.Table + " j ON j." + quote(q.Join.On[1]) + " = r." + quote(q.Join.On[0])
	}
	var sel, group []string
	kinds := map[string]*data.FieldDef{}
	for i, g := range q.GroupBy {
		if err := c.orderable(g); err != nil {
			return nil, err
		}
		kinds[g] = c.Def.Field(g)
		expr := c.column(g, alias)
		if f := c.Def.Field(g); f != nil {
			expr = selectSQL(f, alias)
		}
		sel = append(sel, fmt.Sprintf("%s AS g%d", expr, i))
		group = append(group, fmt.Sprintf("g%d", i))
	}
	names := map[string]string{}
	for i, m := range q.Measures {
		if m.As == "" || names[m.As] != "" {
			return nil, fmt.Errorf("each measure has a name of its own: %w", api.ErrInvalid)
		}
		var expr string
		switch m.Op {
		case "count":
			expr = "count(*)"
			if m.Field != "" {
				return nil, fmt.Errorf("count takes no field: %w", api.ErrInvalid)
			}
		case "sum", "avg", "min", "max":
			k, ok := c.Kind(m.Field)
			if !ok {
				return nil, fmt.Errorf("unknown field %s in a measure: %w", m.Field, api.ErrInvalid)
			}
			numeric := k.Type == filter.Integer || k.Type == filter.Number
			if (m.Op == "sum" || m.Op == "avg") && !numeric {
				return nil, fmt.Errorf("%s of %s, which is not a number: %w", m.Op, m.Field, api.ErrInvalid)
			}
			if err := c.orderable(m.Field); err != nil {
				return nil, err
			}
			col := c.column(m.Field, alias)
			switch {
			case m.Op == "sum" && k.Type == filter.Integer:
				expr = "sum(" + col + ")::bigint"
			case m.Op == "sum" || m.Op == "avg":
				expr = m.Op + "(" + col + ")::float8"
			case k.Type == filter.Date:
				expr = "to_char(" + m.Op + "(" + col + "), 'YYYY-MM-DD')"
			default:
				expr = m.Op + "(" + col + ")"
			}
		default:
			return nil, fmt.Errorf("unknown measure %q: %w", m.Op, api.ErrInvalid)
		}
		names[m.As] = fmt.Sprintf("m%d", i)
		sel = append(sel, fmt.Sprintf("%s AS m%d", expr, i))
	}
	var order []string
	for _, o := range q.OrderBy {
		col := ""
		for i, g := range q.GroupBy {
			if g == o.Field {
				col = fmt.Sprintf("g%d", i)
			}
		}
		if m, ok := names[o.Field]; ok {
			col = m
		}
		if col == "" {
			return nil, fmt.Errorf("aggregates order by a group field or a measure, not %s: %w", o.Field, api.ErrInvalid)
		}
		if o.Descending {
			col += " DESC"
		}
		order = append(order, col)
	}
	sql := "SELECT " + strings.Join(sel, ", ") + " FROM " + from + " WHERE " + cond
	if len(group) > 0 {
		sql += " GROUP BY " + strings.Join(group, ", ")
	}
	if len(order) > 0 {
		sql += " ORDER BY " + strings.Join(order, ", ")
	} else if len(group) > 0 {
		sql += " ORDER BY " + strings.Join(group, ", ")
	}
	limit := q.Limit
	if limit <= 0 || limit > data.MaxLimit {
		limit = data.MaxLimit
	}
	sql += fmt.Sprintf(" LIMIT %d", limit)
	rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, sql, ar...)
	if err != nil {
		return nil, queryErr(err)
	}
	defer rows.Close()
	var out []data.Group
	for rows.Next() {
		vs, err := rows.Values()
		if err != nil {
			return nil, err
		}
		g := data.Group{Group: api.Values{}, Values: api.Values{}}
		for i, name := range q.GroupBy {
			v := vs[i]
			if f := kinds[name]; f != nil {
				if v, err = valueOut(f, v); err != nil {
					return nil, err
				}
			} else if t, ok := v.(time.Time); ok {
				v = t.UTC()
			}
			g.Group[name] = v
		}
		for i, m := range q.Measures {
			v := vs[len(q.GroupBy)+i]
			if t, ok := v.(time.Time); ok {
				v = t.UTC()
			}
			g.Values[m.As] = v
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// checkJoin checks the join of an aggregate: two reference fields of the
// same target, and comparisons of comparable fields.
func checkJoin(c, jc *Collection, j *data.Join) error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%s: %w", fmt.Sprintf(format, a...), api.ErrInvalid)
	}
	f0, f1 := c.Def.Field(j.On[0]), jc.Def.Field(j.On[1])
	if f0 == nil || f0.Type != "ref" || f0.Collection == "" {
		return bad("%s is not a reference of %s", j.On[0], c.Def.Name)
	}
	if f1 == nil || f1.Type != "ref" || f1.Collection == "" {
		return bad("%s is not a reference of %s", j.On[1], jc.Def.Name)
	}
	if f0.Collection != f1.Collection {
		return bad("%s and %s refer to different collections", j.On[0], j.On[1])
	}
	if len(j.Against) < 1 || len(j.Against) > 5 {
		return bad("a join compares 1 to 5 fields")
	}
	for _, ag := range j.Against {
		if !data.Contains([]string{"eq", "lt", "lte", "gt", "gte"}, ag.Op) {
			return bad("%q is not a comparison", ag.Op)
		}
		if err := c.orderable(ag.Field); err != nil {
			return err
		}
		if err := jc.orderable(ag.Joined); err != nil {
			return err
		}
		k0, _ := c.Kind(ag.Field)
		k1, _ := jc.Kind(ag.Joined)
		if k0.Type != k1.Type {
			return bad("%s and %s are not comparable", ag.Field, ag.Joined)
		}
	}
	return nil
}

// sqlOp is a comparison's SQL.
func sqlOp(op string) string {
	switch op {
	case "eq":
		return "="
	case "lt":
		return "<"
	case "lte":
		return "<="
	case "gt":
		return ">"
	case "gte":
		return ">="
	}
	return "="
}

// History returns a row's changes, newest first.
func (d *Data) History(ctx context.Context, a api.Actor, ref data.Ref, id [16]byte, limit int, after string) ([]data.HistoryEntry, string, error) {
	c, w, err := d.prepare(ctx, a, ref)
	if err != nil {
		return nil, "", err
	}
	rs, err := d.byIDs(ctx, c, w, [][16]byte{id}, true)
	if err != nil {
		return nil, "", err
	}
	if len(rs) == 0 {
		return nil, "", fmt.Errorf("no row %s in %s: %w", filter.FormatUUID(id), ref, api.ErrNotFound)
	}
	limit = limitOf(limit)
	before := int64(1<<62 - 1)
	if after != "" {
		n, err := strconv.ParseInt(after, 10, 64)
		if err != nil {
			return nil, "", fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		before = n
	}
	rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, `SELECT id, rev, at, principal, changes::text FROM magpie.history
		WHERE app = $1 AND collection = $2 AND row_id = $3 AND id < $4 ORDER BY id DESC LIMIT $5`,
		c.App, c.Def.Name, id, before, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []data.HistoryEntry
	var last int64
	for rows.Next() {
		var hid, rev int64
		var e data.HistoryEntry
		var raw string
		if err := rows.Scan(&hid, &rev, &e.At, &e.By, &raw); err != nil {
			return nil, "", err
		}
		if len(out) == limit {
			return out, strconv.FormatInt(last, 10), nil
		}
		e.Rev, e.At = uint64(rev), e.At.UTC()
		v, err := dyn.Unmarshal([]byte(raw))
		if err != nil {
			return nil, "", err
		}
		e.Changes = map[string]data.FieldChange{}
		if m, ok := v.(map[string]any); ok {
			for k, x := range m {
				ch, _ := x.(map[string]any)
				var fc data.FieldChange
				fc.Before, fc.HasBefore = ch["b"]
				fc.After, fc.HasAfter = ch["a"]
				e.Changes[k] = fc
			}
		}
		out = append(out, e)
		last = hid
	}
	return out, "", rows.Err()
}

// queryErr turns a refused value into ErrInvalid.
func queryErr(err error) error {
	if err != nil && isCheck(err) {
		return fmt.Errorf("%v: %w", err, api.ErrInvalid)
	}
	return err
}

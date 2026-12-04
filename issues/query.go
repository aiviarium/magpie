package issues

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/aiviarium/rookery/platform/api"
)

// NoOne in a filter's assignees matches issues assigned to no one.
const NoOne = "none"

// Filter selects issues. Each list that is not empty must match; an
// empty one matches all.
type Filter struct {
	// Spaces are where to look; the caller has narrowed them to those the
	// actor may view. Empty matches nothing.
	Spaces     [][16]byte
	States     []string
	Categories []string
	Priorities []int
	Assignees  []string // people, or NoOne
	Labels     [][16]byte
	Cycles     [][16]byte
	Parent     *[16]byte
	Text       string
	// IDs, when set, are the only issues that may match.
	IDs [][16]byte
}

// Sorts.
const (
	SortManual   = "manual"
	SortCreated  = "created"
	SortUpdated  = "updated"
	SortPriority = "priority"
	SortDue      = "due"
)

// Sorts are the orders a list takes.
var Sorts = []string{SortManual, SortCreated, SortUpdated, SortPriority, SortDue}

// sortKey is an order's key: an expression whose value and the id order
// the issues, and whether it runs down.
var sortKey = map[string]struct {
	expr string
	desc bool
}{
	SortManual:   {"i.rank", false},
	SortCreated:  {"i.created_at", true},
	SortUpdated:  {"i.updated_at", true},
	SortPriority: {"((CASE WHEN i.priority = 0 THEN 5 ELSE i.priority END)::text || ' ' || i.rank)", false},
	SortDue:      {"(coalesce(to_char(i.due, 'YYYY-MM-DD'), '9999-99-99') || ' ' || i.rank)", false},
}

// Query is a page of issues to list.
type Query struct {
	Filter Filter
	Sort   string
	Limit  int
	After  string // a cursor of the page before
}

// DefaultLimit and MaxLimit bound a page.
const (
	DefaultLimit = 50
	MaxLimit     = WatchLimit
)

// cursor is a position in a list: the sort key's value and the id.
type cursor struct {
	Sort string `json:"s"`
	Key  string `json:"k"`
	ID   string `json:"i"`
}

func (c cursor) String() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func parseCursor(s, sort string) (cursor, error) {
	var c cursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || c.Sort != sort {
		return c, fmt.Errorf("not a cursor of this list: %w", api.ErrInvalid)
	}
	return c, nil
}

// where is the SQL condition of a filter, with its arguments from n+1.
func (f Filter) where(args *[]any) string {
	arg := func(v any) string {
		*args = append(*args, v)
		return fmt.Sprintf("$%d", len(*args))
	}
	conds := []string{"i.space_id = ANY(" + arg(f.Spaces) + ")"}
	if len(f.IDs) > 0 {
		conds = append(conds, "i.id = ANY("+arg(f.IDs)+")")
	}
	if len(f.States) > 0 {
		conds = append(conds, "i.state = ANY("+arg(f.States)+")")
	}
	if len(f.Categories) > 0 {
		conds = append(conds, "i.category = ANY("+arg(f.Categories)+")")
	}
	if len(f.Priorities) > 0 {
		conds = append(conds, "i.priority = ANY("+arg(f.Priorities)+")")
	}
	if len(f.Assignees) > 0 {
		people := slices.DeleteFunc(slices.Clone(f.Assignees), func(p string) bool { return p == NoOne })
		var or []string
		if len(people) > 0 {
			or = append(or, "EXISTS (SELECT 1 FROM rookery.issue_assignees a WHERE a.issue = i.id AND a.principal = ANY("+arg(people)+"))")
		}
		if len(people) < len(f.Assignees) {
			or = append(or, "NOT EXISTS (SELECT 1 FROM rookery.issue_assignees a WHERE a.issue = i.id)")
		}
		conds = append(conds, "("+strings.Join(or, " OR ")+")")
	}
	if len(f.Labels) > 0 {
		conds = append(conds, "EXISTS (SELECT 1 FROM rookery.issue_label_links k WHERE k.issue = i.id AND k.label = ANY("+arg(f.Labels)+"))")
	}
	if len(f.Cycles) > 0 {
		conds = append(conds, "i.cycle = ANY("+arg(f.Cycles)+")")
	}
	if f.Parent != nil {
		conds = append(conds, "i.parent = "+arg(*f.Parent))
	}
	for _, w := range strings.Fields(f.Text) {
		p := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(w) + "%"
		conds = append(conds, "(i.title ILIKE "+arg(p)+" OR (s.key || '-' || i.number) ILIKE "+arg(p)+")")
	}
	return strings.Join(conds, " AND ")
}

// Check checks what a filter names.
func (f Filter) Check() error {
	for _, c := range f.Categories {
		if !slices.Contains(Categories, c) {
			return fmt.Errorf("no such category %q: %w", c, api.ErrInvalid)
		}
	}
	for _, p := range f.Priorities {
		if p < 0 || p >= len(Priorities) {
			return fmt.Errorf("no such priority: %w", api.ErrInvalid)
		}
	}
	for _, p := range f.Assignees {
		if p != NoOne && !strings.HasPrefix(p, "user:") {
			return fmt.Errorf("an assignee to filter by is a person or none, not %q: %w", p, api.ErrInvalid)
		}
	}
	if len(f.Text) > 200 {
		return fmt.Errorf("the words to match are at most 200 bytes: %w", api.ErrInvalid)
	}
	return nil
}

// List is a page of the issues that match, in an order; next is the
// cursor of the next page, or "" on the last.
func (s *Issues) List(ctx context.Context, q Query) ([]Issue, string, error) {
	if err := q.Filter.Check(); err != nil {
		return nil, "", err
	}
	if q.Sort == "" {
		q.Sort = SortManual
	}
	key, ok := sortKey[q.Sort]
	if !ok {
		return nil, "", fmt.Errorf("no such order %q: %w", q.Sort, api.ErrInvalid)
	}
	if q.Limit <= 0 {
		q.Limit = DefaultLimit
	}
	q.Limit = min(q.Limit, MaxLimit)
	if len(q.Filter.Spaces) == 0 {
		return []Issue{}, "", nil
	}
	args := []any{}
	where := q.Filter.where(&args)
	// The key as text orders as the key does: times are written so.
	keyText := key.expr
	if q.Sort == SortCreated || q.Sort == SortUpdated {
		keyText = "to_char(" + key.expr + " AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US')"
	}
	dir, cmp := "ASC", ">"
	if key.desc {
		dir, cmp = "DESC", "<"
	}
	if q.After != "" {
		c, err := parseCursor(q.After, q.Sort)
		if err != nil {
			return nil, "", err
		}
		args = append(args, c.Key, c.ID)
		where += fmt.Sprintf(" AND (%s COLLATE \"C\", i.id::text) %s ($%d COLLATE \"C\", $%d)", keyText, cmp, len(args)-1, len(args))
	}
	args = append(args, q.Limit+1)
	sql := "SELECT " + issueColumns + ", " + keyText + issueFrom + " WHERE " + where +
		fmt.Sprintf(" ORDER BY %s COLLATE \"C\" %s, i.id::text %s LIMIT $%d", keyText, dir, dir, len(args))
	rows, err := s.q(ctx).Query(ctx, sql, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	list := []Issue{}
	keys := []string{}
	for rows.Next() {
		var i Issue
		var k string
		if err := rows.Scan(&i.ID, &i.Space, &i.SpaceKey, &i.Number, &i.Title, &i.State, &i.Category, &i.Priority, &i.Estimate,
			&i.Due, &i.Cycle, &i.Parent, &i.Rank, &i.Description, &i.CreatedBy, &i.CreatedAt, &i.UpdatedAt,
			&i.StartedAt, &i.CompletedAt, &i.CanceledAt, &k); err != nil {
			return nil, "", err
		}
		list, keys = append(list, i), append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	rows.Close()
	next := ""
	if len(list) > q.Limit {
		list, keys = list[:q.Limit], keys[:q.Limit]
		last := list[q.Limit-1]
		next = cursor{Sort: q.Sort, Key: keys[q.Limit-1], ID: uuidText(last.ID)}.String()
	}
	if err := s.fill(ctx, list); err != nil {
		return nil, "", err
	}
	return list, next, nil
}

// uuidText is an id as Postgres writes a uuid as text.
func uuidText(id [16]byte) string {
	const hexd = "0123456789abcdef"
	b := make([]byte, 0, 36)
	for n, x := range id {
		if n == 4 || n == 6 || n == 8 || n == 10 {
			b = append(b, '-')
		}
		b = append(b, hexd[x>>4], hexd[x&15])
	}
	return string(b)
}

package issues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dyn"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// View is a saved filter of a space's issues.
type View struct {
	ID        [16]byte
	Space     [16]byte
	Owner     string
	Shared    bool
	Name      string
	Filter    Filter // its Spaces are left empty
	Sort      string
	Display   api.Values
	UpdatedAt time.Time
}

// storedFilter is a filter as a view keeps it, in JSON.
type storedFilter struct {
	States     []string `json:"states,omitempty"`
	Categories []string `json:"categories,omitempty"`
	Priorities []int    `json:"priorities,omitempty"`
	Assignees  []string `json:"assignees,omitempty"`
	Labels     []string `json:"labels,omitempty"`
	Cycles     []string `json:"cycles,omitempty"`
	Parent     string   `json:"parent,omitempty"`
	Text       string   `json:"text,omitempty"`
}

func hexes(list [][16]byte) []string {
	out := make([]string, len(list))
	for n, id := range list {
		out[n] = ids.Hex(id)
	}
	return out
}

func unhex(list []string) [][16]byte {
	out := make([][16]byte, 0, len(list))
	for _, h := range list {
		if id, ok := ids.Parse(h); ok {
			out = append(out, id)
		}
	}
	return out
}

func filterJSON(f Filter) ([]byte, error) {
	sf := storedFilter{States: f.States, Categories: f.Categories, Priorities: f.Priorities, Assignees: f.Assignees,
		Labels: hexes(f.Labels), Cycles: hexes(f.Cycles), Text: f.Text}
	if f.Parent != nil {
		sf.Parent = ids.Hex(*f.Parent)
	}
	return json.Marshal(sf)
}

func filterOf(b []byte) (Filter, error) {
	var sf storedFilter
	if err := json.Unmarshal(b, &sf); err != nil {
		return Filter{}, err
	}
	f := Filter{States: sf.States, Categories: sf.Categories, Priorities: sf.Priorities, Assignees: sf.Assignees,
		Labels: unhex(sf.Labels), Cycles: unhex(sf.Cycles), Text: sf.Text}
	if p, ok := ids.Parse(sf.Parent); ok {
		f.Parent = &p
	}
	return f, nil
}

const viewColumns = "id, space_id, owner, shared, name, filter, sort, display, updated_at"

func scanView(r pgx.Row) (View, error) {
	var v View
	var filter, display []byte
	err := r.Scan(&v.ID, &v.Space, &v.Owner, &v.Shared, &v.Name, &filter, &v.Sort, &display, &v.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, fmt.Errorf("no such view: %w", api.ErrNotFound)
	}
	if err != nil {
		return v, err
	}
	if v.Filter, err = filterOf(filter); err != nil {
		return v, err
	}
	v.Display, err = dyn.UnmarshalValues(display)
	return v, err
}

// Views are a space's shared views and a person's own, by name.
func (s *Issues) Views(ctx context.Context, space [16]byte, owner string) ([]View, error) {
	rows, err := s.q(ctx).Query(ctx, "SELECT "+viewColumns+" FROM rookery.issue_views WHERE space_id = $1 AND (shared OR owner = $2) ORDER BY lower(name), id",
		space, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []View{}
	for rows.Next() {
		v, err := scanView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetView is one view.
func (s *Issues) GetView(ctx context.Context, id [16]byte) (View, error) {
	return scanView(s.q(ctx).QueryRow(ctx, "SELECT "+viewColumns+" FROM rookery.issue_views WHERE id = $1", id))
}

// SaveView saves a view: a new one when its id is zero. The caller checked
// who may.
func (s *Issues) SaveView(ctx context.Context, v View) (View, error) {
	name, err := checkName("view", v.Name)
	if err != nil {
		return View{}, err
	}
	if err := v.Filter.Check(); err != nil {
		return View{}, err
	}
	if v.Sort != "" && !slices.Contains(Sorts, v.Sort) {
		return View{}, fmt.Errorf("no such order %q: %w", v.Sort, api.ErrInvalid)
	}
	filter, err := filterJSON(v.Filter)
	if err != nil {
		return View{}, err
	}
	if v.Display == nil {
		v.Display = api.Values{}
	}
	display, err := dyn.MarshalValues(v.Display)
	if err != nil {
		return View{}, fmt.Errorf("%v: %w", err, api.ErrInvalid)
	}
	if len(display) > 64<<10 {
		return View{}, fmt.Errorf("a view's display is at most 64 KiB: %w", api.ErrInvalid)
	}
	if _, err := s.SpaceOf(ctx, v.Space); err != nil {
		return View{}, err
	}
	if v.ID == ([16]byte{}) {
		return scanView(s.q(ctx).QueryRow(ctx, `INSERT INTO rookery.issue_views (id, space_id, owner, shared, name, filter, sort, display)
			VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8::jsonb) RETURNING `+viewColumns,
			ids.New(), v.Space, v.Owner, v.Shared, name, string(filter), v.Sort, string(display)))
	}
	return scanView(s.q(ctx).QueryRow(ctx, `UPDATE rookery.issue_views SET shared = $2, name = $3, filter = $4::jsonb, sort = $5,
		display = $6::jsonb, updated_at = now() WHERE id = $1 RETURNING `+viewColumns,
		v.ID, v.Shared, name, string(filter), v.Sort, string(display)))
}

// DeleteView deletes a view. It reports whether there was one.
func (s *Issues) DeleteView(ctx context.Context, id [16]byte) (bool, error) {
	tag, err := s.q(ctx).Exec(ctx, "DELETE FROM rookery.issue_views WHERE id = $1", id)
	return err == nil && tag.RowsAffected() > 0, err
}

package issues

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// Label is a label of a space's issues.
type Label struct {
	ID          [16]byte
	Space       [16]byte
	Name        string
	Color       string
	Description string
}

const labelColumns = "id, space_id, name, color, description"

func scanLabel(r pgx.Row) (Label, error) {
	var l Label
	err := r.Scan(&l.ID, &l.Space, &l.Name, &l.Color, &l.Description)
	if errors.Is(err, pgx.ErrNoRows) {
		return l, fmt.Errorf("no such label: %w", api.ErrNotFound)
	}
	return l, err
}

func labelErr(err error) error {
	if isUnique(err) {
		return fmt.Errorf("the space has a label of that name: %w", api.ErrExists)
	}
	return err
}

func checkName(what, n string) (string, error) {
	n = strings.TrimSpace(n)
	if n == "" || len(n) > 100 {
		return "", fmt.Errorf("a %s's name is 1 to 100 bytes: %w", what, api.ErrInvalid)
	}
	return n, nil
}

// Labels are a space's labels, by name.
func (s *Issues) Labels(ctx context.Context, space [16]byte) ([]Label, error) {
	rows, err := s.q(ctx).Query(ctx, "SELECT "+labelColumns+" FROM rookery.issue_labels WHERE space_id = $1 ORDER BY lower(name)", space)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Label{}
	for rows.Next() {
		l, err := scanLabel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// GetLabel is one label.
func (s *Issues) GetLabel(ctx context.Context, id [16]byte) (Label, error) {
	return scanLabel(s.q(ctx).QueryRow(ctx, "SELECT "+labelColumns+" FROM rookery.issue_labels WHERE id = $1", id))
}

// CreateLabel makes a label in a space with a key.
func (s *Issues) CreateLabel(ctx context.Context, l Label) (Label, error) {
	name, err := checkName("label", l.Name)
	if err != nil {
		return Label{}, err
	}
	if _, err := s.SpaceOf(ctx, l.Space); err != nil {
		return Label{}, err
	}
	out, err := scanLabel(s.q(ctx).QueryRow(ctx, `INSERT INTO rookery.issue_labels (id, space_id, name, color, description)
		VALUES ($1, $2, $3, $4, $5) RETURNING `+labelColumns, ids.New(), l.Space, name, l.Color, l.Description))
	return out, labelErr(err)
}

// LabelChange is changes to a label; nil fields stay.
type LabelChange struct {
	Name, Color, Description *string
}

// UpdateLabel changes a label.
func (s *Issues) UpdateLabel(ctx context.Context, id [16]byte, ch LabelChange) (Label, error) {
	if ch.Name != nil {
		n, err := checkName("label", *ch.Name)
		if err != nil {
			return Label{}, err
		}
		ch.Name = &n
	}
	out, err := scanLabel(s.q(ctx).QueryRow(ctx, `UPDATE rookery.issue_labels SET name = coalesce($2, name), color = coalesce($3, color),
		description = coalesce($4, description) WHERE id = $1 RETURNING `+labelColumns, id, ch.Name, ch.Color, ch.Description))
	return out, labelErr(err)
}

// DeleteLabel deletes a label and takes it off its issues. It reports
// whether there was one.
func (s *Issues) DeleteLabel(ctx context.Context, id [16]byte, by string) (bool, error) {
	var found bool
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		l, err := scanLabel(tx.QueryRow(ctx, "SELECT "+labelColumns+" FROM rookery.issue_labels WHERE id = $1 FOR UPDATE", id))
		if errors.Is(err, api.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		rows, err := tx.Query(ctx, "SELECT issue FROM rookery.issue_label_links WHERE label = $1", id)
		if err != nil {
			return err
		}
		var touched [][16]byte
		for rows.Next() {
			var i [16]byte
			if err := rows.Scan(&i); err != nil {
				rows.Close()
				return err
			}
			touched = append(touched, i)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.issue_labels WHERE id = $1", id); err != nil {
			return err
		}
		for _, i := range touched {
			if err := s.record(ctx, tx, i, l.Space, by, "labels", idsValue([][16]byte{id}), idsValue(nil)); err != nil {
				return err
			}
		}
		return nil
	})
	return found, err
}

// ---- cycles

// Cycle is a span of time a space plans issues for, from Starts to the
// day before Ends.
type Cycle struct {
	ID        [16]byte
	Space     [16]byte
	Number    int
	Name      string
	Starts    string
	Ends      string
	Issues    int
	Completed int
}

const cycleColumns = `c.id, c.space_id, c.number, c.name, to_char(c.starts, 'YYYY-MM-DD'), to_char(c.ends, 'YYYY-MM-DD'),
	(SELECT count(*) FROM rookery.issues i WHERE i.cycle = c.id),
	(SELECT count(*) FROM rookery.issues i WHERE i.cycle = c.id AND i.category = 'completed')`

func scanCycle(r pgx.Row) (Cycle, error) {
	var c Cycle
	err := r.Scan(&c.ID, &c.Space, &c.Number, &c.Name, &c.Starts, &c.Ends, &c.Issues, &c.Completed)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, fmt.Errorf("no such cycle: %w", api.ErrNotFound)
	}
	return c, err
}

func checkSpan(starts, ends string) error {
	if err := CheckDate("the first day", starts); err != nil {
		return err
	}
	if err := CheckDate("the end", ends); err != nil {
		return err
	}
	if ends <= starts {
		return fmt.Errorf("a cycle ends after it starts: %w", api.ErrInvalid)
	}
	return nil
}

// Cycles are a space's cycles, by number.
func (s *Issues) Cycles(ctx context.Context, space [16]byte) ([]Cycle, error) {
	rows, err := s.q(ctx).Query(ctx, "SELECT "+cycleColumns+" FROM rookery.issue_cycles c WHERE c.space_id = $1 ORDER BY c.number", space)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Cycle{}
	for rows.Next() {
		c, err := scanCycle(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetCycle is one cycle.
func (s *Issues) GetCycle(ctx context.Context, id [16]byte) (Cycle, error) {
	return scanCycle(s.q(ctx).QueryRow(ctx, "SELECT "+cycleColumns+" FROM rookery.issue_cycles c WHERE c.id = $1", id))
}

// CreateCycle makes a cycle, numbered in its space.
func (s *Issues) CreateCycle(ctx context.Context, c Cycle) (Cycle, error) {
	if err := checkSpan(c.Starts, c.Ends); err != nil {
		return Cycle{}, err
	}
	if _, err := s.SpaceOf(ctx, c.Space); err != nil {
		return Cycle{}, err
	}
	id := ids.New()
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('rookery.issue_cycles:' || $1::uuid::text, 0))", c.Space); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO rookery.issue_cycles (id, space_id, number, name, starts, ends)
			VALUES ($1, $2, (SELECT coalesce(max(number), 0) + 1 FROM rookery.issue_cycles WHERE space_id = $2), $3, $4::date, $5::date)`,
			id, c.Space, strings.TrimSpace(c.Name), c.Starts, c.Ends)
		return err
	})
	if err != nil {
		return Cycle{}, err
	}
	return s.GetCycle(ctx, id)
}

// CycleChange is changes to a cycle; nil fields stay.
type CycleChange struct {
	Name, Starts, Ends *string
}

// UpdateCycle changes a cycle.
func (s *Issues) UpdateCycle(ctx context.Context, id [16]byte, ch CycleChange) (Cycle, error) {
	c, err := s.GetCycle(ctx, id)
	if err != nil {
		return c, err
	}
	if ch.Starts != nil {
		c.Starts = *ch.Starts
	}
	if ch.Ends != nil {
		c.Ends = *ch.Ends
	}
	if ch.Name != nil {
		c.Name = strings.TrimSpace(*ch.Name)
	}
	if err := checkSpan(c.Starts, c.Ends); err != nil {
		return Cycle{}, err
	}
	if _, err := s.q(ctx).Exec(ctx, "UPDATE rookery.issue_cycles SET name = $2, starts = $3::date, ends = $4::date WHERE id = $1",
		id, c.Name, c.Starts, c.Ends); err != nil {
		return Cycle{}, err
	}
	return s.GetCycle(ctx, id)
}

// DeleteCycle deletes a cycle; its issues keep going without one. It
// reports whether there was one.
func (s *Issues) DeleteCycle(ctx context.Context, id [16]byte, by string) (bool, error) {
	var found bool
	err := dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var space [16]byte
		err := tx.QueryRow(ctx, "SELECT space_id FROM rookery.issue_cycles WHERE id = $1 FOR UPDATE", id).Scan(&space)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		rows, err := tx.Query(ctx, "SELECT id FROM rookery.issues WHERE cycle = $1", id)
		if err != nil {
			return err
		}
		var touched [][16]byte
		for rows.Next() {
			var i [16]byte
			if err := rows.Scan(&i); err != nil {
				rows.Close()
				return err
			}
			touched = append(touched, i)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.issue_cycles WHERE id = $1", id); err != nil {
			return err
		}
		for _, i := range touched {
			if err := s.record(ctx, tx, i, space, by, "cycle", ids.Hex(id), nil); err != nil {
				return err
			}
		}
		return nil
	})
	return found, err
}

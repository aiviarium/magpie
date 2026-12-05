package issues

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dyn"
)

// SignalKey is the store's signal a write to issues sends, at commit.
const SignalKey = "issues"

// Activity is one thing that happened to an issue.
type Activity struct {
	Seq   uint64
	Issue [16]byte
	Space [16]byte
	At    time.Time
	By    string
	Kind  string
	Old   api.Value
	New   api.Value
}

// record appends to the activity in tx. Writers take one lock first, so
// entries commit in the order of their seqs, and a watch that reads after
// the last seq it saw misses none.
func (s *Issues) record(ctx context.Context, tx pgx.Tx, issue, space [16]byte, by, kind string, old, new api.Value) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('rookery.issue_activity', 0))"); err != nil {
		return err
	}
	o, err := jsonOf(old)
	if err != nil {
		return err
	}
	n, err := jsonOf(new)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO rookery.issue_activity (issue, space_id, by, kind, old, new) VALUES ($1, $2, $3, $4, $5::jsonb, $6::jsonb)`,
		issue, space, by, kind, o, n); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "SELECT pg_notify('rookery_signals', $1)", SignalKey)
	return err
}

func jsonOf(v api.Value) (*string, error) {
	if v == nil {
		return nil, nil
	}
	b, err := dyn.Marshal(v)
	if err != nil {
		return nil, err
	}
	s := string(b)
	return &s, nil
}

func valueOf(b []byte) (api.Value, error) {
	if b == nil {
		return nil, nil
	}
	return dyn.Unmarshal(b)
}

// Hidden are the kinds of activity History leaves out: a move in the
// manual order says nothing to a reader.
var Hidden = []string{"moved"}

// History is an issue's activity, oldest first, after a seq, at most
// limit entries; next is the seq to go on after, or 0 at the end.
func (s *Issues) History(ctx context.Context, issue [16]byte, after uint64, limit int) ([]Activity, uint64, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.q(ctx).Query(ctx, `SELECT seq, issue, space_id, at, by, kind, old, new FROM rookery.issue_activity
		WHERE issue = $1 AND seq > $2 AND NOT kind = ANY($3) ORDER BY seq LIMIT $4`, issue, int64(after), Hidden, limit+1)
	if err != nil {
		return nil, 0, err
	}
	out, err := scanActivity(rows)
	if err != nil {
		return nil, 0, err
	}
	var next uint64
	if len(out) > limit {
		out = out[:limit]
		next = out[limit-1].Seq
	}
	return out, next, nil
}

func scanActivity(rows pgx.Rows) ([]Activity, error) {
	defer rows.Close()
	out := []Activity{}
	for rows.Next() {
		var a Activity
		var seq int64
		var o, n []byte
		if err := rows.Scan(&seq, &a.Issue, &a.Space, &a.At, &a.By, &a.Kind, &o, &n); err != nil {
			return nil, err
		}
		a.Seq = uint64(seq)
		var err error
		if a.Old, err = valueOf(o); err != nil {
			return nil, err
		}
		if a.New, err = valueOf(n); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// head is the newest seq of the activity.
func (s *Issues) head(ctx context.Context) (uint64, error) {
	var h int64
	err := s.q(ctx).QueryRow(ctx, "SELECT coalesce(max(seq), 0) FROM rookery.issue_activity").Scan(&h)
	return uint64(h), err
}

// WatchLimit is the most issues a watch's snapshot holds.
const WatchLimit = 2000

// Event is what a watch sends: a snapshot, an issue that matches now, or
// the id of one that no longer does.
type Event struct {
	Snapshot []Issue
	Changed  *Issue
	Removed  *[16]byte
}

// Watch sends the issues that match f, then each change to them, until
// ctx ends. spaces says which spaces the watcher may view now: when that
// changes, the watch starts over with a new snapshot. f.Spaces are
// ignored; f is matched in those spaces.
func (s *Issues) Watch(ctx context.Context, f Filter, spaces func(ctx context.Context) ([][16]byte, error), send func(Event) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := s.wake(ctx)
	var last uint64
	var reach string
	members := map[[16]byte]bool{}
	start := func() error {
		h, err := s.head(ctx)
		if err != nil {
			return err
		}
		sp, err := spaces(ctx)
		if err != nil {
			return err
		}
		reach = fmt.Sprint(sp)
		f.Spaces = sp
		list := []Issue{}
		if len(sp) > 0 {
			if list, _, err = s.List(ctx, Query{Filter: f, Sort: SortManual, Limit: WatchLimit}); err != nil {
				return err
			}
		}
		last = h
		clear(members)
		for _, i := range list {
			members[i.ID] = true
		}
		return send(Event{Snapshot: list})
	}
	if err := start(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
		sp, err := spaces(ctx)
		if err != nil {
			return err
		}
		if fmt.Sprint(sp) != reach {
			if err := start(); err != nil {
				return err
			}
			continue
		}
		// Every entry since the last moves the watch on; those of the
		// spaces it sees name the issues to read again.
		rows, err := s.q(ctx).Query(ctx, "SELECT issue, space_id, seq FROM rookery.issue_activity WHERE seq > $1 ORDER BY seq", int64(last))
		if err != nil {
			return err
		}
		var touched [][16]byte
		for rows.Next() {
			var id, space [16]byte
			var seq int64
			if err := rows.Scan(&id, &space, &seq); err != nil {
				rows.Close()
				return err
			}
			last = max(last, uint64(seq))
			if slices.Contains(sp, space) && !slices.Contains(touched, id) {
				touched = append(touched, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(touched) == 0 {
			continue
		}
		g := f
		g.Spaces, g.IDs = sp, touched
		now, _, err := s.List(ctx, Query{Filter: g, Sort: SortManual, Limit: len(touched)})
		if err != nil {
			return err
		}
		matched := map[[16]byte]bool{}
		for n := range now {
			matched[now[n].ID] = true
			members[now[n].ID] = true
			if err := send(Event{Changed: &now[n]}); err != nil {
				return err
			}
		}
		for _, id := range touched {
			if members[id] && !matched[id] {
				delete(members, id)
				if err := send(Event{Removed: &id}); err != nil {
					return err
				}
			}
		}
	}
}

// wake is told of writes, by the store's signal or else by polling.
func (s *Issues) wake(ctx context.Context) <-chan struct{} {
	out := make(chan struct{}, 1)
	poke := func() {
		select {
		case out <- struct{}{}:
		default:
		}
	}
	poll := s.o.Poll
	if poll <= 0 {
		poll = 2 * time.Second
		if s.o.Signals == nil {
			poll = 200 * time.Millisecond
		}
	}
	var sig <-chan struct{}
	if s.o.Signals != nil {
		sig = s.o.Signals.Signal(ctx, SignalKey)
	}
	go func() {
		t := time.NewTicker(poll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-sig:
				poke()
			case <-t.C:
				poke()
			}
		}
	}()
	return out
}

// SeqCursor is a position in an issue's activity, as a cursor.
func SeqCursor(seq uint64) string { return strconv.FormatUint(seq, 10) }

// SeqAfter reads a cursor History gave.
func SeqAfter(c string) (uint64, error) {
	if c == "" {
		return 0, nil
	}
	// Seqs are bigserials: a cursor past the largest int64 is none History gave.
	n, err := strconv.ParseUint(c, 10, 64)
	if err != nil || n > math.MaxInt64 {
		return 0, fmt.Errorf("not a cursor of this list: %w", api.ErrInvalid)
	}
	return n, nil
}

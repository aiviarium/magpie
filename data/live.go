package data

import (
	"context"
	"fmt"
	"time"

	"github.com/aiviarium/sparrow/go/status"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

// LiveEvent is one event of a live query: exactly one field is set.
type LiveEvent struct {
	Page   *Page
	Change *RowChange
	// Reset: the result could not be kept current; a new page follows.
	Reset error
}

// RowChange is a change to a live query's result.
type RowChange struct {
	Op  string // added, changed, removed
	ID  [16]byte
	Row *Row // nil when removed
}

// MaxLiveChanges is how many changes a live query follows in one round;
// past that it resets.
const MaxLiveChanges = 1000

// head is the newest seq on the feed. Writers take the counter's row lock
// until they commit, so every change up to it has committed.
func (d *Data) head(ctx context.Context) (head, trimmed uint64, err error) {
	var h, t int64
	err = dbtx.On(ctx, d.o.Pool).QueryRow(ctx, "SELECT seq, trimmed_through FROM rookery.change_counter").Scan(&h, &t)
	return uint64(h), uint64(t), err
}

// wake receives after a change to one of the collections, or once per
// poll interval.
func (d *Data) wake(ctx context.Context, cs []*Collection) <-chan struct{} {
	out := make(chan struct{}, 1)
	poke := func() {
		select {
		case out <- struct{}{}:
		default:
		}
	}
	poll := d.o.Poll
	if poll <= 0 {
		poll = 2 * time.Second
		if d.o.Signals == nil {
			poll = 200 * time.Millisecond
		}
	}
	if d.o.Signals != nil {
		for _, c := range cs {
			ch := d.o.Signals.Signal(ctx, "data:"+c.Plugin+"/"+c.Def.Name)
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case <-ch:
						poke()
					}
				}
			}()
		}
	}
	go func() {
		t := time.NewTicker(poll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				poke()
			}
		}
	}()
	return out
}

// Live sends a query's first page, then each change to its result, until
// ctx ends or send fails.
func (d *Data) Live(ctx context.Context, a api.Actor, q Query, send func(LiveEvent) error) error {
	c, w, err := d.prepare(ctx, a, q.Collection)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := d.wake(ctx, []*Collection{c})
	q.After = ""
	var last uint64
	members := map[[16]byte]bool{}
	// reach is what the caller may read, to notice when it changes.
	reach := func() (string, error) {
		var ar args
		s, err := d.scopeSQL(ctx, c, w, q.Spaces, level(c.Def.access().Read), &ar, "")
		return fmt.Sprint(s, ar), err
	}
	var reached string
	first := func() error {
		h, _, err := d.head(ctx)
		if err != nil {
			return err
		}
		if reached, err = reach(); err != nil {
			return err
		}
		p, err := d.find(ctx, c, w, q)
		if err != nil {
			return err
		}
		last = h
		clear(members)
		for _, r := range p.Rows {
			members[r.ID] = true
		}
		return send(LiveEvent{Page: &p})
	}
	if err := first(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
		_, trimmed, err := d.head(ctx)
		if err != nil {
			return err
		}
		// A grant given or taken away changes the whole result.
		reachNow, err := reach()
		if err != nil {
			return err
		}
		if reachNow != reached {
			if err := send(LiveEvent{Reset: fmt.Errorf("what the caller may read changed: %w", api.ErrPrecondition)}); err != nil {
				return err
			}
			if err := first(); err != nil {
				return err
			}
			continue
		}
		if trimmed > last {
			if err := send(LiveEvent{Reset: fmt.Errorf("the feed no longer reaches back to the result: %w", api.ErrPrecondition)}); err != nil {
				return err
			}
			if err := first(); err != nil {
				return err
			}
			continue
		}
		rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, `SELECT seq, id FROM rookery.changes WHERE plugin = $1 AND collection = $2 AND seq > $3
			ORDER BY seq LIMIT $4`, c.Plugin, c.Def.Name, int64(last), MaxLiveChanges+1)
		if err != nil {
			return err
		}
		var changed [][16]byte
		seen := map[[16]byte]bool{}
		n := 0
		for rows.Next() {
			var seq int64
			var id [16]byte
			if err := rows.Scan(&seq, &id); err != nil {
				rows.Close()
				return err
			}
			n++
			last = uint64(seq)
			if !seen[id] {
				seen[id] = true
				changed = append(changed, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if n > MaxLiveChanges {
			if err := send(LiveEvent{Reset: fmt.Errorf("too many changes at once: %w", api.ErrPrecondition)}); err != nil {
				return err
			}
			if err := first(); err != nil {
				return err
			}
			continue
		}
		// Which of the changed rows match now, as the caller may read them
		// now.
		var ar args
		cond, err := d.where(ctx, c, w, &q, &ar, "")
		if err != nil {
			return err
		}
		res, err := dbtx.On(ctx, d.o.Pool).Query(ctx, "SELECT "+c.columns("")+" FROM "+c.Table+" WHERE "+cond+" AND id = ANY("+ar.add(changed)+"::uuid[])", ar...)
		if err != nil {
			return err
		}
		now, err := c.scan(res)
		if err != nil {
			return err
		}
		match := map[[16]byte]*Row{}
		for i := range now {
			match[now[i].ID] = &now[i]
		}
		for _, id := range changed {
			r, ok := match[id]
			var ev *RowChange
			switch {
			case ok && members[id]:
				ev = &RowChange{Op: "changed", ID: id, Row: r}
			case ok:
				members[id] = true
				ev = &RowChange{Op: "added", ID: id, Row: r}
			case members[id]:
				delete(members, id)
				ev = &RowChange{Op: "removed", ID: id}
			}
			if ev != nil {
				if err := send(LiveEvent{Change: ev}); err != nil {
					return err
				}
			}
		}
	}
}

// FeedEvent is a change of a row on the change feed.
type FeedEvent struct {
	Seq        uint64
	Collection Ref
	Op         string
	ID         [16]byte
	Space      *[16]byte
	At         time.Time
	By         string
	Row        *Row // nil when it is gone
}

// ErrTrimmed is the failure of a feed that no longer reaches back to
// where it was asked to start.
func errTrimmed(after, trimmed uint64) error {
	return api.Fail(uint64(status.OutOfRange), "data.feed.trimmed",
		fmt.Sprintf("the feed keeps changes after %d, not after %d", trimmed, after))
}

// FeedBatch is how many changes the feed reads at once.
const FeedBatch = 500

// Changes sends every change of the given collections, which must be the
// actor's own namespace's, after a position (nil: from now), until ctx
// ends or send fails.
func (d *Data) Changes(ctx context.Context, a api.Actor, refs []Ref, after *uint64, send func(FeedEvent) error) error {
	if len(refs) == 0 || len(refs) > 100 {
		return fmt.Errorf("follow 1 to 100 collections: %w", api.ErrInvalid)
	}
	var cs []*Collection
	byName := map[string]*Collection{}
	var plugins, names []string
	for _, ref := range refs {
		if !a.Trusted() && (a.Plugin == "" || a.Plugin != ref.Namespace) {
			return fmt.Errorf("the feed of %s is %s's: %w", ref, ref.Namespace, api.ErrDenied)
		}
		c, err := d.Collection(ctx, ref.Namespace, ref.Name)
		if err != nil {
			return err
		}
		cs = append(cs, c)
		byName[c.Plugin+"/"+c.Def.Name] = c
		plugins, names = append(plugins, c.Plugin), append(names, c.Def.Name)
	}
	head, trimmed, err := d.head(ctx)
	if err != nil {
		return err
	}
	last := head
	if after != nil {
		if *after < trimmed {
			return errTrimmed(*after, trimmed)
		}
		last = *after
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := d.wake(ctx, cs)
	for {
		_, trimmed, err := d.head(ctx)
		if err != nil {
			return err
		}
		if last < trimmed {
			return errTrimmed(last, trimmed)
		}
		rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, `SELECT c.seq, c.plugin, c.collection, c.op, c.id, c.space_id, c.at, c.by
			FROM rookery.changes c JOIN unnest($1::text[], $2::text[]) AS w(plugin, collection)
			ON c.plugin = w.plugin AND c.collection = w.collection
			WHERE c.seq > $3 ORDER BY c.seq LIMIT $4`, plugins, names, int64(last), FeedBatch)
		if err != nil {
			return err
		}
		var evs []FeedEvent
		for rows.Next() {
			var e FeedEvent
			var seq int64
			var space *[16]byte
			if err := rows.Scan(&seq, &e.Collection.Namespace, &e.Collection.Name, &e.Op, &e.ID, &space, &e.At, &e.By); err != nil {
				rows.Close()
				return err
			}
			e.Seq, e.Space, e.At = uint64(seq), space, e.At.UTC()
			evs = append(evs, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, e := range evs {
			c := byName[e.Collection.Namespace+"/"+e.Collection.Name]
			if e.Op != "purge" {
				rs, err := dbtx.On(ctx, d.o.Pool).Query(ctx, "SELECT "+c.columns("")+" FROM "+c.Table+" WHERE id = $1", e.ID)
				if err != nil {
					return err
				}
				got, err := c.scan(rs)
				if err != nil {
					return err
				}
				if len(got) == 1 {
					e.Row = &got[0]
				}
			}
			if err := send(e); err != nil {
				return err
			}
			last = e.Seq
		}
		if len(evs) == FeedBatch {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
	}
}

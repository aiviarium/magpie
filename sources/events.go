package sources

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/dyn"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// The kinds of target.
const (
	TargetRepository = "repository"
	TargetRevision   = "revision"
	TargetBranch     = "branch"
	TargetChange     = "change"
)

// Target is what a status, action or event is about.
type Target struct {
	Repository [16]byte
	Kind       string
	// Ref is a revision's or branch's id, for those kinds.
	Ref string
	// Change is a change request, for that kind.
	Change *[16]byte
}

// key is the target as one text.
func (t Target) key() string {
	if t.Kind == TargetChange && t.Change != nil {
		return "change:" + ids.Hex(*t.Change)
	}
	return t.Kind + ":" + t.Ref
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// CheckTarget checks that a target is well formed and that its change
// request is of its repository.
func (s *Sources) CheckTarget(ctx context.Context, t Target) (Target, error) {
	switch t.Kind {
	case TargetRepository:
		t.Ref, t.Change = "", nil
	case TargetRevision, TargetBranch:
		ref, err := line(t.Kind, t.Ref, MaxRef, true)
		if err != nil {
			return t, err
		}
		t.Ref, t.Change = ref, nil
	case TargetChange:
		if t.Change == nil {
			return t, fmt.Errorf("a change request's target names it: %w", api.ErrInvalid)
		}
		var repo [16]byte
		err := s.q(ctx).QueryRow(ctx, "SELECT repository FROM rookery.change_requests WHERE id = $1", *t.Change).Scan(&repo)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && repo != t.Repository) {
			return t, fmt.Errorf("the repository has no such change request: %w", api.ErrNotFound)
		}
		if err != nil {
			return t, err
		}
		t.Ref = ""
	default:
		return t, fmt.Errorf("no such kind of target as %q: %w", t.Kind, api.ErrInvalid)
	}
	return t, nil
}

// Event is an entry of a timeline.
type Event struct {
	Seq    int64
	Target Target
	// Kind is what happened, such as rookery.change.opened.
	Kind      string
	Namespace string
	Actor     string
	At        time.Time
	Summary   string
	Link      string
	Data      api.Value
}

// eventKind is an event's kind: dot-separated lowercase words.
var eventKind = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z0-9][a-z0-9_-]*)*$`)

// record adds an event in tx. The advisory lock orders seqs as commits.
func (s *Sources) record(ctx context.Context, tx pgx.Tx, e Event) (Event, error) {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('rookery.source_events', 0))"); err != nil {
		return e, err
	}
	data, err := jsonOf(e.Data)
	if err != nil {
		return e, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO rookery.source_events (seq, repository, kind, ref, change, event, namespace, actor, summary, link, data)
		VALUES ((SELECT coalesce(max(seq), 0) + 1 FROM rookery.source_events), $1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb)
		RETURNING seq, at`, e.Target.Repository, e.Target.Kind, nullable(e.Target.Ref), e.Target.Change, e.Kind, e.Namespace, e.Actor,
		e.Summary, nullable(e.Link), data).Scan(&e.Seq, &e.At)
	if err != nil {
		return e, err
	}
	_, err = tx.Exec(ctx, "SELECT pg_notify('rookery_signals', $1)", SignalEvents)
	return e, err
}

func jsonOf(v api.Value) (*string, error) {
	if v == nil {
		return nil, nil
	}
	b, err := dyn.Marshal(v)
	if err != nil {
		return nil, err
	}
	str := string(b)
	return &str, nil
}

func valueOf(b []byte) (api.Value, error) {
	if b == nil {
		return nil, nil
	}
	return dyn.Unmarshal(b)
}

// AppendEvent adds an event of a namespace to a target's timeline. The
// kinds that start with rookery. are Rookery's own.
func (s *Sources) AppendEvent(ctx context.Context, e Event) (Event, error) {
	t, err := s.CheckTarget(ctx, e.Target)
	if err != nil {
		return e, err
	}
	e.Target = t
	if !eventKind.MatchString(e.Kind) || len(e.Kind) > 100 {
		return e, fmt.Errorf("an event's kind is dot-separated lowercase words: %w", api.ErrInvalid)
	}
	if strings.HasPrefix(e.Kind, "rookery.") || e.Kind == "rookery" {
		return e, fmt.Errorf("the events of kind rookery.* are Rookery's own: %w", api.ErrInvalid)
	}
	if e.Summary, err = line("summary", e.Summary, MaxTitle, true); err != nil {
		return e, err
	}
	if e.Link, err = line("link", e.Link, MaxLocator, false); err != nil {
		return e, err
	}
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		e, err = s.record(ctx, tx, e)
		return err
	})
	return e, err
}

// EventQuery selects a timeline's events, oldest first.
type EventQuery struct {
	Repository [16]byte
	Change     *[16]byte
	After      int64
	Limit      int
}

const eventColumns = "seq, repository, kind, ref, change, event, namespace, actor, summary, link, data, at"

func scanEvent(row pgx.Row) (Event, error) {
	var e Event
	var ref, link *string
	var data []byte
	if err := row.Scan(&e.Seq, &e.Target.Repository, &e.Target.Kind, &ref, &e.Target.Change, &e.Kind, &e.Namespace, &e.Actor,
		&e.Summary, &link, &data, &e.At); err != nil {
		return e, err
	}
	if ref != nil {
		e.Target.Ref = *ref
	}
	if link != nil {
		e.Link = *link
	}
	var err error
	e.Data, err = valueOf(data)
	return e, err
}

// Events are a page of a timeline, and whether more follow.
func (s *Sources) Events(ctx context.Context, q EventQuery) ([]Event, bool, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultEvents
	}
	limit = min(limit, MaxEvents)
	rows, err := s.q(ctx).Query(ctx, "SELECT "+eventColumns+` FROM rookery.source_events
		WHERE repository = $1 AND ($2::uuid IS NULL OR change = $2) AND seq > $3 ORDER BY seq LIMIT $4`,
		q.Repository, q.Change, q.After, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}

// WatchEvents sends a timeline's events after q.After, then each new one,
// until ctx ends or check or send fails. check runs before each read.
func (s *Sources) WatchEvents(ctx context.Context, q EventQuery, check func(ctx context.Context) error, send func(Event) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := s.wake(ctx, SignalEvents)
	for {
		if err := check(ctx); err != nil {
			return err
		}
		for {
			list, more, err := s.Events(ctx, EventQuery{Repository: q.Repository, Change: q.Change, After: q.After, Limit: MaxEvents})
			if err != nil {
				return err
			}
			for _, e := range list {
				if err := send(e); err != nil {
					return err
				}
				q.After = e.Seq
			}
			if !more {
				break
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
	}
}

// wake is told of writes under a signal key, by the store's signal or
// else by polling.
func (s *Sources) wake(ctx context.Context, key string) <-chan struct{} {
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
		sig = s.o.Signals.Signal(ctx, key)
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

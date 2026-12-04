package messages

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
)

// Cursor is a conversation to watch, after which change.
type Cursor struct {
	Conversation [16]byte
	// After is the last change already seen; with Now, the watch starts
	// at the conversation's version instead.
	After int64
	Now   bool
}

// Event is a change in a watched conversation: one of its fields is set.
type Event struct {
	Message      *Message
	Conversation *Conversation
	// Removed is a message removed for good.
	Removed *[16]byte
}

// watchBatch is the most changes a watch reads at once.
const watchBatch = 500

// Watch sends each change in the cursors' conversations, until ctx ends or
// check or send fails. check runs on every wake, before changes are read,
// so a watcher who lost access learns nothing more. Of the read changes,
// only viewer's own are sent: how far they have read.
func (m *Messages) Watch(ctx context.Context, cursors []Cursor, viewer string, check func(ctx context.Context) error, send func(Event) error) error {
	if len(cursors) == 0 || len(cursors) > MaxWatch {
		return fmt.Errorf("a watch follows 1 to %d conversations: %w", MaxWatch, api.ErrInvalid)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := m.wake(ctx)
	after := make(map[[16]byte]int64, len(cursors))
	for _, c := range cursors {
		after[c.Conversation] = c.After
		if c.Now {
			var v int64
			err := m.q(ctx).QueryRow(ctx, "SELECT version FROM rookery.conversations WHERE id = $1", c.Conversation).Scan(&v)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("no such conversation: %w", api.ErrNotFound)
			}
			if err != nil {
				return err
			}
			after[c.Conversation] = v
		}
	}
	for {
		if err := check(ctx); err != nil {
			return err
		}
		for {
			n, err := m.forward(ctx, after, viewer, send)
			if err != nil {
				return err
			}
			if n < watchBatch {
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

type change struct {
	conv      [16]byte
	seq       int64
	kind      string
	msg       *[16]byte
	principal *string
}

// forward sends the changes after the cursors and moves them on. It
// answers how many it read.
func (m *Messages) forward(ctx context.Context, after map[[16]byte]int64, viewer string, send func(Event) error) (int, error) {
	convs := make([][16]byte, 0, len(after))
	afters := make([]int64, 0, len(after))
	for id, a := range after {
		convs, afters = append(convs, id), append(afters, a)
	}
	rows, err := m.q(ctx).Query(ctx, `SELECT c.conversation, c.seq, c.kind, c.message, c.principal
		FROM rookery.message_changes c JOIN unnest($1::uuid[], $2::bigint[]) AS w (conv, after) ON c.conversation = w.conv AND c.seq > w.after
		ORDER BY c.seq LIMIT $3`, convs, afters, watchBatch)
	if err != nil {
		return 0, err
	}
	var list []change
	for rows.Next() {
		var c change
		if err := rows.Scan(&c.conv, &c.seq, &c.kind, &c.msg, &c.principal); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(list) == 0 {
		return 0, nil
	}
	// Each message and conversation is read once, as it is now, and sent
	// at its first change in the batch.
	var want [][16]byte
	for _, c := range list {
		if c.kind == "message" && c.msg != nil {
			want = append(want, *c.msg)
		}
	}
	msgs, err := m.messagesByID(ctx, want)
	if err != nil {
		return 0, err
	}
	sentMsg := map[[16]byte]bool{}
	sentConv := map[[16]byte]bool{}
	for _, c := range list {
		after[c.conv] = max(after[c.conv], c.seq)
		var ev Event
		switch c.kind {
		case "message":
			x, ok := msgs[*c.msg]
			if !ok || sentMsg[x.ID] {
				continue
			}
			sentMsg[x.ID] = true
			ev.Message = &x
		case "removed":
			id := *c.msg
			ev.Removed = &id
		case "read", "conversation":
			if (c.kind == "read" && (c.principal == nil || *c.principal != viewer)) || sentConv[c.conv] {
				continue
			}
			conv, err := m.Get(ctx, c.conv)
			if err != nil {
				return 0, err
			}
			sentConv[c.conv] = true
			ev.Conversation = &conv
		default:
			continue
		}
		if err := send(ev); err != nil {
			return 0, err
		}
	}
	return len(list), nil
}

// wake is told of writes, by the store's signal or else by polling.
func (m *Messages) wake(ctx context.Context) <-chan struct{} {
	out := make(chan struct{}, 1)
	poke := func() {
		select {
		case out <- struct{}{}:
		default:
		}
	}
	poll := m.o.Poll
	if poll <= 0 {
		poll = 2 * time.Second
		if m.o.Signals == nil {
			poll = 200 * time.Millisecond
		}
	}
	var sig <-chan struct{}
	if m.o.Signals != nil {
		sig = m.o.Signals.Signal(ctx, SignalKey)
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

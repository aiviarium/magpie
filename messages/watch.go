package messages

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/internal/ids"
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
	// Dropped is a conversation the watch no longer follows: it was deleted,
	// or the watcher may no longer read it. The others go on.
	Dropped *[16]byte
}

// ErrGone is what a watch's check answers for a conversation that the
// watcher can no longer read, or that is not there: the watch drops it and
// goes on with the others. Any other error ends the watch.
var ErrGone = errors.New("the conversation is gone or not readable")

// watchBatch is the most changes a watch reads at once.
const watchBatch = 500

// Watch sends each change in the cursors' conversations, until ctx ends,
// every conversation is dropped, or check or send fails. check runs for each
// conversation on every wake, before changes are read, so a watcher who lost
// access learns nothing more of it. A conversation that is gone, which check
// answers with ErrGone for or that is deleted meanwhile, is dropped and
// reported as a Dropped event; the others keep streaming. Of the read
// changes, only viewer's own are sent: how far they have read.
func (m *Messages) Watch(ctx context.Context, cursors []Cursor, viewer string, check func(ctx context.Context, conversation [16]byte) error, send func(Event) error) error {
	if len(cursors) == 0 || len(cursors) > MaxWatch {
		return fmt.Errorf("a watch follows 1 to %d conversations: %w", MaxWatch, api.ErrInvalid)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := m.wake(ctx)
	after := make(map[[16]byte]int64, len(cursors))
	// drop stops following a conversation and tells the watcher.
	drop := func(conv [16]byte) error {
		delete(after, conv)
		return send(Event{Dropped: &conv})
	}
	for _, c := range cursors {
		after[c.Conversation] = c.After
		if c.Now {
			h, err := m.head(ctx)
			if err != nil {
				return err
			}
			after[c.Conversation] = h
		}
	}
	for {
		// Dropped in the order of the cursors, so a watcher sees the same drops in the same order.
		for _, c := range cursors {
			if _, ok := after[c.Conversation]; !ok {
				continue
			}
			err := check(ctx, c.Conversation)
			if errors.Is(err, ErrGone) {
				if err := drop(c.Conversation); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
		}
		if len(after) == 0 {
			return nil
		}
		for {
			n, err := m.forward(ctx, after, viewer, send, drop)
			if err != nil {
				return err
			}
			if n < watchBatch {
				break
			}
		}
		if len(after) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
	}
}

// forward sends the changes after the cursors and moves them on. It
// answers how many it read.
func (m *Messages) forward(ctx context.Context, after map[[16]byte]int64, viewer string, send func(Event) error, drop func([16]byte) error) (int, error) {
	uris := make([]any, 0, len(after))
	from := int64(math.MaxInt64)
	for id, a := range after {
		uris = append(uris, ids.Hex(id))
		if a < from {
			from = a
		}
	}
	p, err := m.o.Data.Find(ctx, actor, data.Query{Collection: changesRef,
		Where:   map[string]any{"conversation": map[string]any{"in": uris}, "seq": map[string]any{"gt": from}},
		OrderBy: []data.Order{{Field: "seq"}}, Limit: watchBatch})
	if err != nil {
		return 0, err
	}
	list := make([]change, len(p.Rows))
	var want [][16]byte
	for i, r := range p.Rows {
		list[i] = changeOf(r)
		if list[i].kind == ChangeMessage && list[i].msg != nil {
			want = append(want, *list[i].msg)
		}
	}
	msgs, err := m.messagesByID(ctx, want)
	if err != nil {
		return 0, err
	}
	convs := map[[16]byte]Conversation{}
	sentMsg := map[[16]byte]bool{}
	sentConv := map[[16]byte]bool{}
	for _, c := range list {
		if _, ok := after[c.conv]; !ok {
			continue
		}
		if c.seq <= after[c.conv] {
			// Read again from a lower conversation's position.
			continue
		}
		after[c.conv] = max(after[c.conv], c.seq)
		var ev Event
		switch c.kind {
		case ChangeMessage:
			if c.msg == nil {
				continue
			}
			x, ok := msgs[*c.msg]
			if !ok || sentMsg[x.ID] {
				continue
			}
			sentMsg[x.ID] = true
			ev.Message = &x
		case ChangeRemoved:
			if c.msg == nil {
				continue
			}
			id := *c.msg
			ev.Removed = &id
		case ChangeRead, ChangeConversation:
			if c.kind == ChangeRead && (c.principal == nil || *c.principal != viewer) || sentConv[c.conv] {
				continue
			}
			conv, ok := convs[c.conv]
			if !ok {
				conv, err = m.getConversation(ctx, c.conv)
				if errors.Is(err, api.ErrNotFound) {
					// Deleted since the change: the check would say so at the next wake, and this is sooner.
					if err := drop(c.conv); err != nil {
						return 0, err
					}
					continue
				}
				if err != nil {
					return 0, err
				}
				convs[c.conv] = conv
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

// messagesByID answers the messages that exist, by id.
func (m *Messages) messagesByID(ctx context.Context, ids [][16]byte) (map[[16]byte]Message, error) {
	out := map[[16]byte]Message{}
	if len(ids) == 0 {
		return out, nil
	}
	rs, err := m.o.Data.Get(ctx, actor, messagesRef, ids, false)
	if err != nil {
		return nil, err
	}
	list := make([]Message, len(rs))
	for i, r := range rs {
		list[i] = messageOf(r)
	}
	if err := m.reactions(ctx, list); err != nil {
		return nil, err
	}
	for _, x := range list {
		out[x.ID] = x
	}
	return out, nil
}

// wake is told of new entries in the changes log, or else polls.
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
		sig = m.o.Signals.Signal(ctx, signalChanges)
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

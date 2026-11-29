// Package events is api.Events in memory: an event reaches the
// subscribers of this process that listen at that moment and whose
// principal its audience includes. Nothing is kept. A subscriber that
// falls behind loses events rather than slowing the sender, and the
// sender learns how many were dropped.
package events

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/rookery/platform/api"
)

// Buffer is how many events a subscriber may fall behind by.
const Buffer = 256

// Bus is the subscribers of one process.
type Bus struct {
	// Access decides an audience of a space; nil lets nobody in.
	Access func() api.Access

	mu   sync.Mutex
	subs map[*sub]struct{}
}

type sub struct {
	who   api.Actor
	names []string
	ch    chan api.Event
}

var _ api.Events = (*Bus)(nil)

// New returns a bus.
func New(access func() api.Access) *Bus {
	return &Bus{Access: access, subs: map[*sub]struct{}{}}
}

// Match reports whether a name matches a pattern: equal, or a prefix
// ending in *.
func Match(pattern, name string) bool {
	if p, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(name, p)
	}
	return pattern == name
}

// Publish implements api.Events.
func (b *Bus) Publish(ctx context.Context, e api.Event) (delivered, dropped int) {
	if e.At.IsZero() {
		e.At = time.Now()
	}
	b.mu.Lock()
	var to []*sub
	for s := range b.subs {
		for _, p := range s.names {
			if Match(p, e.Name) {
				to = append(to, s)
				break
			}
		}
	}
	b.mu.Unlock()
	for _, s := range to {
		if !b.reaches(ctx, e.Audience, s.who) {
			continue
		}
		select {
		case s.ch <- e:
			delivered++
		default:
			dropped++
		}
	}
	return delivered, dropped
}

func (b *Bus) reaches(ctx context.Context, a api.Audience, who api.Actor) bool {
	if len(a.Principals) > 0 {
		for _, p := range a.Principals {
			if p == who.Principal {
				return true
			}
		}
		return false
	}
	if a.Space != "" {
		if who.Trusted() {
			return true
		}
		if b.Access == nil {
			return false
		}
		l, err := b.Access().Level(ctx, who.Principal, a.Space)
		return err == nil && l >= api.LevelView
	}
	return true
}

// Subscribe implements api.Events.
func (b *Bus) Subscribe(ctx context.Context, who api.Actor, names []string) <-chan api.Event {
	s := &sub{who: who, names: append([]string(nil), names...), ch: make(chan api.Event, Buffer)}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	go func() {
		<-ctx.Done()
		b.mu.Lock()
		delete(b.subs, s)
		b.mu.Unlock()
	}()
	return s.ch
}

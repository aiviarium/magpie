package messages

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/settings"
)

// RetentionKey is the setting, in namespace magpie, of how many days
// messages are kept.
const RetentionKey = "magpie.messages.retention"

var zero = 0.0

// Setting declares RetentionKey, at global and space scope: a channel
// takes its space's value, and direct and group conversations the
// installation's.
var Setting = settings.Declaration{Namespace: "magpie", Key: RetentionKey, Title: "Message retention", Type: "integer",
	Category: "Messages", Scopes: []settings.Scope{settings.ScopeGlobal, settings.ScopeSpace}, Default: int64(0), Minimum: &zero,
	Description: "How many days a message is kept after it is posted; 0 keeps messages. A channel takes its space's value, and direct and group conversations the installation's. A thread goes with its first message."}

// Retention is how many days a channel of space keeps messages, or with
// space nil, a direct or group conversation; 0 keeps them.
func (m *Messages) Retention(ctx context.Context, space *[16]byte) (int, error) {
	if m.o.Settings == nil {
		return 0, nil
	}
	r, err := m.o.Settings.Get(ctx, "magpie", RetentionKey, settings.Target{Space: space})
	if err != nil {
		return 0, err
	}
	// Whole days, at most a million, kept in an int64 and bounded before
	// it becomes an int.
	const most = 1_000_000
	var days int64
	switch v := r.Value.(type) {
	case int64:
		days = v
	case uint64:
		days = most
		if v < most {
			days = int64(v)
		}
	case float64:
		days = floatDays(v, most)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			days = n
		} else if f, err := v.Float64(); err == nil {
			days = floatDays(f, most)
		}
	}
	if days <= 0 {
		return 0, nil
	}
	if days > most {
		return most, nil
	}
	return int(days), nil
}

// Prune removes the messages that retention no longer keeps, as of now.
// It answers how many messages went.
func (m *Messages) Prune(ctx context.Context, now time.Time) (int, error) {
	type conversation struct {
		id    [16]byte
		space *[16]byte
		kind  string
	}
	var convs []conversation
	err := m.all(ctx, data.Query{Collection: conversationsRef}, func(r data.Row) error {
		c := conversation{id: r.ID, kind: str(r.Values["kind"])}
		if s := str(r.Values["space"]); s != "" {
			if id, ok := ids.Parse(s); ok {
				c.space = &id
			}
		}
		convs = append(convs, c)
		return nil
	})
	if err != nil {
		return 0, err
	}
	days := map[[16]byte]int{}
	global := -1
	removed := 0
	for _, c := range convs {
		var d int
		if c.space == nil {
			if global < 0 {
				if global, err = m.Retention(ctx, nil); err != nil {
					return removed, err
				}
			}
			d = global
		} else if have, ok := days[*c.space]; ok {
			d = have
		} else {
			if d, err = m.Retention(ctx, c.space); err != nil {
				return removed, err
			}
			days[*c.space] = d
		}
		if d == 0 {
			continue
		}
		n, err := m.prune(ctx, c.id, c.kind == KindChannel, now.Add(-time.Duration(d)*24*time.Hour))
		removed += n
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// prune removes a conversation's messages posted before cutoff, with their
// threads.
func (m *Messages) prune(ctx context.Context, id [16]byte, channel bool, cutoff time.Time) (int, error) {
	seen := map[[16]byte]bool{}
	var gone [][16]byte
	add := func(rs []data.Row) {
		for _, r := range rs {
			if !seen[r.ID] {
				seen[r.ID] = true
				gone = append(gone, r.ID)
			}
		}
	}
	old := []data.Row{}
	err := m.all(ctx, data.Query{Collection: messagesRef, Where: map[string]any{"conversation": conversationURI(id), "createdAt": map[string]any{"lt": cutoff}}},
		func(r data.Row) error { old = append(old, r); return nil })
	if err != nil || len(old) == 0 {
		return 0, err
	}
	add(old)
	roots := make([]any, len(old))
	for i, r := range old {
		roots[i] = MessageURI(r.ID)
	}
	replies := []data.Row{}
	err = m.all(ctx, data.Query{Collection: messagesRef, Where: map[string]any{"thread": map[string]any{"in": roots}}},
		func(r data.Row) error { replies = append(replies, r); return nil })
	if err != nil {
		return 0, err
	}
	add(replies)
	// Replies go before their roots, so no delete is of a row an earlier
	// one cascaded away.
	for i, j := 0, len(gone)-1; i < j; i, j = i+1, j-1 {
		gone[i], gone[j] = gone[j], gone[i]
	}
	n := 0
	for len(gone) > 0 {
		k := min(len(gone), 250)
		chunk := gone[:k]
		gone = gone[k:]
		ops := make([]data.Op, 0, 2*len(chunk))
		for _, mid := range chunk {
			msg := mid
			del := data.Delete{Collection: messagesRef, ID: msg, Purge: true}
			cr := changeRow(id, ChangeRemoved, &msg, "")
			ops = append(ops, data.Op{Delete: &del}, data.Op{Insert: &cr})
		}
		if _, err := m.o.Data.Batch(ctx, actor, ops, ""); err != nil {
			return n, err
		}
		n += len(chunk)
		if channel {
			for _, mid := range chunk {
				m.unindex(ctx, MessageURI(mid))
			}
		}
	}
	if n > 0 {
		m.log.Info("retention removed messages", "conversation", ids.Hex(id), "count", n)
	}
	return n, nil
}

// Run applies retention now and then, until ctx ends. It runs on the
// leader only.
func (m *Messages) Run(ctx context.Context) error {
	every := m.o.PruneEvery
	if every <= 0 {
		every = time.Hour
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if _, err := m.Prune(ctx, time.Now()); err != nil && ctx.Err() == nil {
			m.log.Warn("cannot apply message retention", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// floatDays is a number of days given as a float, as whole days within
// [0, most]; NaN is none.
func floatDays(f float64, most int64) int64 {
	switch {
	case math.IsNaN(f) || f <= 0:
		return 0
	case f >= float64(most):
		return most
	}
	return int64(f)
}

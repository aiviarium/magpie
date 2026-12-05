package messages

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/settings"
)

// RetentionKey is the setting, in namespace rookery, of how many days
// messages are kept.
const RetentionKey = "rookery.messages.retention"

var zero = 0.0

// Setting declares RetentionKey, at global and space scope: a channel
// takes its space's value, and direct and group conversations the
// installation's.
var Setting = settings.Declaration{Namespace: "rookery", Key: RetentionKey, Title: "Message retention", Type: "integer",
	Category: "Messages", Scopes: []settings.Scope{settings.ScopeGlobal, settings.ScopeSpace}, Default: int64(0), Minimum: &zero,
	Description: "How many days a message is kept after it is posted; 0 keeps messages. A channel takes its space's value, and direct and group conversations the installation's. A thread goes with its first message."}

// changesKept is how long the change log keeps a change for watches that
// fell behind.
const changesKept = 24 * time.Hour

// Retention is how many days a channel of space keeps messages, or with
// space nil, a direct or group conversation; 0 keeps them.
func (m *Messages) Retention(ctx context.Context, space *[16]byte) (int, error) {
	if m.o.Settings == nil {
		return 0, nil
	}
	r, err := m.o.Settings.Get(ctx, "rookery", RetentionKey, settings.Target{Space: space})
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

// Prune removes the messages that retention no longer keeps, as of now,
// and the change log's old entries. It answers how many messages went.
func (m *Messages) Prune(ctx context.Context, now time.Time) (int, error) {
	rows, err := m.q(ctx).Query(ctx, "SELECT id, space_id FROM rookery.conversations ORDER BY id")
	if err != nil {
		return 0, err
	}
	type conv struct {
		id    [16]byte
		space *[16]byte
	}
	convs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (conv, error) {
		var c conv
		return c, r.Scan(&c.id, &c.space)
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
		n, err := m.prune(ctx, c.id, now.Add(-time.Duration(d)*24*time.Hour))
		removed += n
		if err != nil {
			return removed, err
		}
	}
	_, err = m.q(ctx).Exec(ctx, "DELETE FROM rookery.message_changes WHERE at < $1", now.Add(-changesKept))
	return removed, err
}

// prune removes a conversation's messages posted before cutoff, with their
// threads.
func (m *Messages) prune(ctx context.Context, id [16]byte, cutoff time.Time) (int, error) {
	var old bool
	if err := m.q(ctx).QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM rookery.messages WHERE conversation = $1 AND created_at < $2)",
		id, cutoff).Scan(&old); err != nil || !old {
		return 0, err
	}
	var gone [][16]byte
	var channel bool
	err := dbtx.Begin(ctx, m.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		c, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		channel = c.Kind == KindChannel
		rows, err := tx.Query(ctx, `DELETE FROM rookery.messages WHERE conversation = $1
			AND (created_at < $2 OR thread IN (SELECT id FROM rookery.messages WHERE conversation = $1 AND created_at < $2))
			RETURNING id`, id, cutoff)
		if err != nil {
			return err
		}
		if gone, err = pgx.CollectRows(rows, pgx.RowTo[[16]byte]); err != nil {
			return err
		}
		for n := range gone {
			if _, err := m.record(ctx, tx, id, "removed", &gone[n], ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if channel {
		for _, msg := range gone {
			m.unindex(ctx, MessageURI(msg))
		}
	}
	if len(gone) > 0 {
		m.log.Info("retention removed messages", "conversation", ids.Hex(id), "count", len(gone))
	}
	return len(gone), nil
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

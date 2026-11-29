package rawsql

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/sparrow/go/status"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

// LeaseFence is a lease a transaction commits under: the commit fails
// with ErrConflict once the lease moved on.
type LeaseFence struct {
	Name  string
	Fence uint64
}

// Message is a topic message a transaction publishes when it commits.
type Message struct {
	Topic   string
	Payload api.Value
}

// Tx is an open transaction of a plugin, on a connection of its own. It
// lives at most Limits.TxTotal and may wait Limits.TxIdle between steps;
// past either it rolls back by itself.
type Tx struct {
	s      *SQL
	plugin string
	by     string
	lease  *LeaseFence

	mu      sync.Mutex
	c       *pgxpool.Conn
	tx      pgx.Tx
	done    bool
	why     error
	msgs    []Message
	idle    *time.Timer
	total   *time.Timer
	release func()
}

var errTxEnded = errors.New("the transaction ended")

// Begin opens a transaction for a plugin, as by (the principal recorded
// on the messages it publishes). With a lease, the lease must be held
// now and is checked again at commit.
func (s *SQL) Begin(ctx context.Context, plugin, by string, lease *LeaseFence) (*Tx, error) {
	s.mu.Lock()
	if s.open[plugin] >= MaxTx {
		s.mu.Unlock()
		return nil, api.Fail(uint64(status.ResourceExhausted), "rookery.sql.transactions",
			fmt.Sprintf("plugin %s has %d transactions open already", plugin, MaxTx))
	}
	s.open[plugin]++
	s.mu.Unlock()
	release := func() {
		s.mu.Lock()
		s.open[plugin]--
		s.mu.Unlock()
	}
	if lease != nil {
		if err := s.checkLease(ctx, dbtx.On(ctx, s.o.Pool), *lease); err != nil {
			release()
			return nil, err
		}
	}
	c, err := s.conn(ctx, plugin)
	if err != nil {
		release()
		return nil, err
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		c.Release()
		release()
		return nil, mapError(err)
	}
	t := &Tx{s: s, plugin: plugin, by: by, lease: lease, c: c, tx: tx, release: release}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.idle = time.AfterFunc(s.o.Limits.TxIdle, func() {
		t.abort(api.Fail(uint64(status.DeadlineExceeded), "rookery.sql.idle", "the transaction was idle for too long"))
	})
	t.total = time.AfterFunc(s.o.Limits.TxTotal, func() {
		t.abort(api.Fail(uint64(status.DeadlineExceeded), "rookery.sql.total", "the transaction ran past its time limit"))
	})
	return t, nil
}

// step runs f in the transaction, keeping it from going idle meanwhile.
func (t *Tx) step(ctx context.Context, f func(ctx context.Context, c *pgx.Conn) error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		if t.why != nil {
			return t.why
		}
		return errTxEnded
	}
	t.idle.Stop()
	defer t.idle.Reset(t.s.o.Limits.TxIdle)
	ctx, cancel := t.s.statementCtx(ctx)
	defer cancel()
	if err := f(ctx, t.c.Conn()); err != nil {
		return err
	}
	return nil
}

// Query runs a statement in the transaction and answers its rows.
func (t *Tx) Query(ctx context.Context, sql string, params []api.Value) (Rows, error) {
	var out Rows
	err := t.step(ctx, func(ctx context.Context, c *pgx.Conn) (err error) {
		out, err = query(ctx, c, sql, params)
		return err
	})
	return out, err
}

// Execute runs a statement in the transaction and answers how many rows
// it touched.
func (t *Tx) Execute(ctx context.Context, sql string, params []api.Value) (uint64, error) {
	var n uint64
	err := t.step(ctx, func(ctx context.Context, c *pgx.Conn) (err error) {
		n, err = execute(ctx, c, sql, params)
		return err
	})
	return n, err
}

// Publish queues a message, published only if the transaction commits.
// The caller checks the topic is the plugin's.
func (t *Tx) Publish(m Message) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return errTxEnded
	}
	if len(t.msgs) >= MaxPublishes {
		return api.Fail(uint64(status.ResourceExhausted), "rookery.sql.publishes", fmt.Sprintf("a transaction publishes at most %d messages", MaxPublishes))
	}
	t.msgs = append(t.msgs, m)
	return nil
}

// Rollback ends the transaction without committing. Calling it after the
// end does nothing.
func (t *Tx) Rollback() { t.abort(nil) }

func (t *Tx) abort(why error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return
	}
	t.finish(why)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := t.tx.Rollback(ctx); err != nil {
		// A connection that cannot roll back is not given back.
		_ = t.c.Conn().Close(ctx)
	}
	t.c.Release()
}

func (t *Tx) finish(why error) {
	t.done, t.why = true, why
	t.idle.Stop()
	t.total.Stop()
	t.release()
}

// Commit commits. With a lease, the platform's own transaction locks the
// lease's row first and keeps it locked while the plugin's commits, so
// the lease cannot move on in between; a lease that moved on fails with
// ErrConflict and rolls back. Messages are published after the commit.
func (t *Tx) Commit(ctx context.Context) error {
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		if t.why != nil {
			return t.why
		}
		return errTxEnded
	}
	t.finish(nil)
	t.mu.Unlock()
	defer t.c.Release()
	var kernel pgx.Tx
	if t.lease != nil {
		var err error
		if kernel, err = dbtx.On(ctx, t.s.o.Pool).Begin(ctx); err != nil {
			_ = t.tx.Rollback(ctx)
			return err
		}
		defer func() { _ = kernel.Rollback(context.WithoutCancel(ctx)) }()
		if err := t.s.checkLease(ctx, kernel, *t.lease); err != nil {
			_ = t.tx.Rollback(ctx)
			return err
		}
	}
	if err := t.tx.Commit(ctx); err != nil {
		return mapError(err)
	}
	if kernel != nil {
		_ = kernel.Commit(ctx)
	}
	return t.s.publish(ctx, t.by, t.msgs)
}

// publish publishes messages in order, a run of one topic at a time.
func (s *SQL) publish(ctx context.Context, by string, msgs []Message) error {
	if len(msgs) == 0 {
		return nil
	}
	if s.o.Platform == nil {
		return errors.New("rawsql: no platform to publish with")
	}
	for i := 0; i < len(msgs); {
		j := i
		var payloads []api.Value
		for j < len(msgs) && msgs[j].Topic == msgs[i].Topic {
			payloads = append(payloads, msgs[j].Payload)
			j++
		}
		if _, _, err := s.o.Platform.Topics().Publish(ctx, msgs[i].Topic, by, payloads); err != nil {
			return fmt.Errorf("the transaction committed, but publishing to %s failed: %w", msgs[i].Topic, err)
		}
		i = j
	}
	return nil
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// checkLease checks that a lease is held at its fence; in a transaction
// it also locks the lease's row until that transaction ends.
func (s *SQL) checkLease(ctx context.Context, q querier, l LeaseFence) error {
	var fence int64
	var holder *string
	var expires *time.Time
	sql := "SELECT fence, holder, expires_at FROM rookery.leases WHERE name = $1"
	if _, ok := q.(pgx.Tx); ok {
		sql += " FOR UPDATE"
	}
	err := q.QueryRow(ctx, sql, l.Name).Scan(&fence, &holder, &expires)
	held := err == nil && holder != nil && uint64(fence) == l.Fence && expires != nil && expires.After(time.Now())
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if !held {
		return fmt.Errorf("%w: the lease %s is not held at fence %d", api.ErrConflict, l.Name, l.Fence)
	}
	return nil
}

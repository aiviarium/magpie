package store

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
)

// LeaderLockKey is the advisory lock that one Rookery server per database
// holds while it leads.
const LeaderLockKey int64 = 0x726f6f6b6c656164 // "rooklead"

// The leader's connection is checked this often, and a check that takes
// longer than leaderCheckTimeout counts as lost: a leader that cannot
// reach the database steps down rather than risk a second leader.
const (
	leaderCheck        = time.Second
	leaderCheckTimeout = 3 * time.Second
)

type leader struct{ s *Store }

// Acquire takes the session-level advisory lock on a connection of its
// own, outside the pool, and keeps that connection for as long as it
// leads. Postgres drops the lock when the connection ends, so a leader
// that dies or is cut off frees it for a standby.
func (l *leader) Acquire(ctx context.Context) (api.Lease, error) {
	cfg := l.s.pool.Config().ConnConfig.Copy()
	for {
		lease, err := l.try(ctx, cfg)
		if lease != nil {
			return lease, nil
		}
		if err != nil {
			l.s.log.Warn("cannot try the leader lock", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-l.s.ctx.Done():
			return nil, api.ErrClosed
		case <-time.After(l.s.o.LeaderPoll):
		}
	}
}

func (l *leader) try(ctx context.Context, cfg *pgx.ConnConfig) (*lease, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(cctx, cfg)
	if err != nil {
		return nil, err
	}
	var ok bool
	if err := conn.QueryRow(cctx, "SELECT pg_try_advisory_lock($1)", LeaderLockKey).Scan(&ok); err != nil || !ok {
		conn.Close(context.Background())
		return nil, err
	}
	ls := &lease{conn: conn, lost: make(chan struct{}), stop: make(chan struct{})}
	ls.done.Add(1)
	go ls.watch()
	return ls, nil
}

type lease struct {
	conn *pgx.Conn
	lost chan struct{}
	stop chan struct{}
	once sync.Once
	done sync.WaitGroup
}

func (ls *lease) Lost() <-chan struct{} { return ls.lost }

func (ls *lease) watch() {
	defer ls.done.Done()
	t := time.NewTicker(leaderCheck)
	defer t.Stop()
	for {
		select {
		case <-ls.stop:
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), leaderCheckTimeout)
		err := ls.conn.Ping(ctx)
		cancel()
		if err != nil {
			ls.end()
			return
		}
	}
}

func (ls *lease) end() {
	ls.once.Do(func() {
		close(ls.lost)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ls.conn.Close(ctx) // ends the session, and with it the lock
	})
}

// Release gives the lock up by closing its connection.
func (ls *lease) Release() {
	select {
	case <-ls.stop:
	default:
		close(ls.stop)
	}
	ls.done.Wait()
	ls.end()
}

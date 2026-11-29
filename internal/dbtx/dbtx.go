// Package dbtx carries a transaction on the context, so that whatever runs
// while it is open queries on it instead of taking another connection from
// the pool.
//
// A goroutine that holds a transaction and waits for a second connection
// of the same pool waits for itself once the pool is used up: a burst of
// writes as large as the pool, each blocked on a row lock another holds,
// stops every one of them. So the platform has one rule: code that runs
// in a transaction takes no connection of its own. Every query of the
// platform's pool goes through On, and every transaction is begun with
// Begin or BeginTx, which put it on the context; the store's users,
// access and the rest called inside a write then run on that write's
// transaction, and see what it has written so far.
//
// A transaction belongs to one pool: On for another pool (a plugin's SQL
// role, say) ignores it. A pgx.Tx is not safe for concurrent use, so a
// context that carries one is not handed to another goroutine.
package dbtx

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Querier is what a pool and a transaction have in common.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

var (
	_ Querier = (*pgxpool.Pool)(nil)
	_ Querier = pgx.Tx(nil)
)

type key struct{}

type open struct {
	pool *pgxpool.Pool
	tx   pgx.Tx
}

// With is ctx carrying tx, a transaction of pool.
func With(ctx context.Context, pool *pgxpool.Pool, tx pgx.Tx) context.Context {
	return context.WithValue(ctx, key{}, open{pool, tx})
}

// Tx is the transaction of pool that ctx carries, if any.
func Tx(ctx context.Context, pool *pgxpool.Pool) (pgx.Tx, bool) {
	o, ok := ctx.Value(key{}).(open)
	if !ok || o.pool != pool {
		return nil, false
	}
	return o.tx, true
}

// On is the transaction of pool that ctx carries, or else pool.
func On(ctx context.Context, pool *pgxpool.Pool) Querier {
	if tx, ok := Tx(ctx, pool); ok {
		return tx
	}
	return pool
}

// Begin runs f in a transaction of pool and commits when f returns nil.
// In a transaction already it is a savepoint of that one. f's context
// carries the new transaction.
func Begin(ctx context.Context, pool *pgxpool.Pool, f func(ctx context.Context, tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, On(ctx, pool), func(tx pgx.Tx) error {
		return f(With(ctx, pool, tx), tx)
	})
}

// BeginTx begins a transaction of pool (a savepoint in one already) and
// answers it with a context that carries it, for a caller that commits
// or rolls back itself.
func BeginTx(ctx context.Context, pool *pgxpool.Pool) (context.Context, pgx.Tx, error) {
	tx, err := On(ctx, pool).Begin(ctx)
	if err != nil {
		return ctx, nil, err
	}
	return With(ctx, pool, tx), tx, nil
}

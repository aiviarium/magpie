package dbtx_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/pgtest"
)

// What runs in a transaction queries on it, savepoints included, and
// takes no other connection: with a pool of one it would wait for itself.
func TestNestedRunsOnTheTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(pgtest.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	other, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if dbtx.On(ctx, pool) != dbtx.Querier(pool) {
		t.Fatal("no transaction, but On is not the pool")
	}
	if _, err := pool.Exec(ctx, "CREATE TABLE rkt_dbtx (n int)"); err != nil {
		t.Fatal(err)
	}
	inner := errors.New("inner rolls back")
	err = dbtx.Begin(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		if dbtx.On(ctx, pool) != dbtx.Querier(tx) {
			t.Error("On in the transaction is not the transaction")
		}
		if dbtx.On(ctx, other) != dbtx.Querier(other) {
			t.Error("another pool's On is the transaction")
		}
		if _, err := dbtx.On(ctx, pool).Exec(ctx, "INSERT INTO rkt_dbtx VALUES (1)"); err != nil {
			return err
		}
		if err := dbtx.Begin(ctx, pool, func(ctx context.Context, _ pgx.Tx) error {
			_, err := dbtx.On(ctx, pool).Exec(ctx, "INSERT INTO rkt_dbtx VALUES (2)")
			if err != nil {
				return err
			}
			return inner
		}); !errors.Is(err, inner) {
			return err
		}
		return dbtx.Begin(ctx, pool, func(ctx context.Context, _ pgx.Tx) error {
			_, err := dbtx.On(ctx, pool).Exec(ctx, "INSERT INTO rkt_dbtx VALUES (3)")
			return err
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	var sum int
	if err := pool.QueryRow(ctx, "SELECT coalesce(sum(n), 0) FROM rkt_dbtx").Scan(&sum); err != nil || sum != 4 {
		t.Fatalf("rows: %d %v, want 1 and 3", sum, err)
	}
}

package store

import (
	"github.com/aiviarium/magpie/pg/migrations"

	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// migrateLockKey serializes migrations of one database between servers.
const migrateLockKey int64 = 0x726f6f6b6d696772 // "rookmigr"

// Migrate applies the migrations a database does not have yet. A database
// newer than this binary (a version it does not know) is an error, so an
// old binary never runs on a newer schema.
func Migrate(ctx context.Context, pool *pgxpool.Pool) (applied int, err error) {
	ms, err := migrations.Migrations()
	if err != nil {
		return 0, err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrateLockKey); err != nil {
		return 0, err
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrateLockKey) }()
	if _, err := conn.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS magpie;
		CREATE TABLE IF NOT EXISTS magpie.schema_migrations (
			version    integer PRIMARY KEY,
			name       text NOT NULL,
			applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return 0, err
	}
	have := map[int]bool{}
	rows, err := conn.Query(ctx, "SELECT version FROM magpie.schema_migrations")
	if err != nil {
		return 0, err
	}
	vs, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		return 0, err
	}
	known := map[int]bool{}
	for _, m := range ms {
		known[m.Version] = true
	}
	for _, v := range vs {
		have[int(v)] = true
		if !known[int(v)] {
			return 0, fmt.Errorf("store: the database has migration %d, which this magpie does not know; run a newer magpie", v)
		}
	}
	for _, m := range ms {
		if have[m.Version] {
			continue
		}
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, m.SQL); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO magpie.schema_migrations (version, name) VALUES ($1, $2)", m.Version, m.Name)
			return err
		})
		if err != nil {
			return applied, fmt.Errorf("store: migration %04d_%s: %w", m.Version, m.Name, err)
		}
		applied++
	}
	return applied, nil
}

// Migration is the newest migration the database has.
func (s *Store) Migration(ctx context.Context) (int, error) {
	var v int
	err := s.pool.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM magpie.schema_migrations").Scan(&v)
	return v, err
}

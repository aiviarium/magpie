package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/sqlite/migrations"
)

// Migrate applies the migrations the database lacks, in order, each in a
// transaction of its own, and answers how many ran. A database newer than
// this binary is refused (storage.backend.migrations_in_order,
// storage.backend.newer_schema_refused).
func Migrate(ctx context.Context, db *sql.DB) (int, error) {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return 0, fmt.Errorf("store: the migrations table: %w", err)
	}
	var have sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT max(version) FROM schema_migrations").Scan(&have); err != nil {
		return 0, err
	}
	ms, err := migrations.All()
	if err != nil {
		return 0, err
	}
	want := 0
	for _, m := range ms {
		if m.Version > want {
			want = m.Version
		}
	}
	if have.Valid && int(have.Int64) > want {
		return 0, fmt.Errorf("store: the database's schema is version %d, newer than this program's %d", have.Int64, want)
	}
	ran := 0
	for _, m := range ms {
		if have.Valid && int64(m.Version) <= have.Int64 {
			continue
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return ran, err
		}
		if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
			_ = tx.Rollback()
			return ran, fmt.Errorf("store: migration %04d_%s: %w", m.Version, m.Name, err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)",
			m.Version, m.Name, now()); err != nil {
			_ = tx.Rollback()
			return ran, err
		}
		if err := tx.Commit(); err != nil {
			return ran, err
		}
		ran++
	}
	return ran, nil
}

// IsUnique reports whether err is a UNIQUE constraint failure.
func IsUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// IsForeignKey reports whether err is a foreign key failure.
func IsForeignKey(err error) bool {
	return err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}

// isCheck reports whether err is a CHECK constraint failure.
func isCheck(err error) bool {
	return err != nil && strings.Contains(err.Error(), "CHECK constraint failed")
}

// notFound turns sql.ErrNoRows into an api error naming what was missing.
func notFound(err error, what string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s: %w", what, api.ErrNotFound)
	}
	return err
}

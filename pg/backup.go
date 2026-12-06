package pg

import (
	"context"
	"errors"
	"io"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/blobs"
	pgblobs "github.com/aiviarium/magpie/pg/blobs"
	"github.com/aiviarium/magpie/pg/migrations"
)

// BackupStore is a backup's view of the database: the blobs' records and
// files, and whether the install holds data a restore would replace.
type BackupStore struct {
	pool  *pgxpool.Pool
	blobs *blobs.Blobs
}

// OpenBackup opens the database at url for a backup, with the blobs' files
// in dir.
func OpenBackup(ctx context.Context, url, dir string) (*BackupStore, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	b, err := blobs.Open(blobs.Options{Storage: pgblobs.Storage{Pool: pool}, Dir: dir})
	if err != nil {
		pool.Close()
		return nil, err
	}
	return &BackupStore{pool: pool, blobs: b}, nil
}

// List answers every blob's record, oldest first.
func (s *BackupStore) List(ctx context.Context) ([]blobs.Blob, error) { return s.blobs.List(ctx) }

// Open reads a blob's bytes.
func (s *BackupStore) Open(b blobs.Blob, offset, length uint64) (io.ReadCloser, uint64, error) {
	return s.blobs.Open(b, offset, length)
}

// Restore writes a blob's file back by its SHA-256.
func (s *BackupStore) Restore(sum []byte, r io.Reader) error { return s.blobs.Restore(sum, r) }

// HasData reports whether the install holds a collection an app declared,
// an entity or a blob. A database with no schema yet holds nothing.
func (s *BackupStore) HasData(ctx context.Context) (bool, error) {
	var has bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM magpie.app_schemas WHERE jsonb_array_length(collections) > 0)
		OR EXISTS (SELECT 1 FROM magpie.entities) OR EXISTS (SELECT 1 FROM magpie.blobs)`).Scan(&has)
	if noSchema(err) {
		return false, nil
	}
	return has, err
}

// Schema is the newest migration the database has; 0 before any.
func (s *BackupStore) Schema(ctx context.Context) (int, error) {
	var v int
	err := s.pool.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM magpie.schema_migrations").Scan(&v)
	if noSchema(err) {
		return 0, nil
	}
	return v, err
}

// NewestSchema is the newest migration this program knows: a backup made
// with a newer one is refused.
func NewestSchema() int {
	ms, err := migrations.Migrations()
	if err != nil || len(ms) == 0 {
		return 0
	}
	return ms[len(ms)-1].Version
}

// noSchema reports Postgres's undefined_table, for a database Magpie has
// not made its schema in yet.
func noSchema(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

// Close closes the database.
func (s *BackupStore) Close() { s.pool.Close() }

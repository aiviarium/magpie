// Package blobs is blobs.Storage on Postgres: the table magpie.blobs, with
// an advisory lock per hash for the exclusion of the files.
package blobs

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/blobs"
	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/pg/dbtx"
)

// Storage keeps the blobs' records in pool.
type Storage struct{ Pool *pgxpool.Pool }

var _ blobs.Storage = Storage{}

func lock(ctx context.Context, tx pgx.Tx, sum []byte) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", hex.EncodeToString(sum))
	return err
}

// Insert implements blobs.Storage.
func (s Storage) Insert(ctx context.Context, b *blobs.Blob, place func() error) error {
	return dbtx.Begin(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lock(ctx, tx, b.SHA256); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO magpie.blobs (id, sha256, size, content_type, name, created_by)
			VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`, b.ID, b.SHA256, int64(b.Size), b.ContentType, b.Name, b.CreatedBy).Scan(&b.CreatedAt); err != nil {
			return err
		}
		return place()
	})
}

// Get implements blobs.Storage.
func (s Storage) Get(ctx context.Context, id [16]byte) (blobs.Blob, error) {
	out := blobs.Blob{ID: id}
	var size int64
	err := dbtx.On(ctx, s.Pool).QueryRow(ctx, "SELECT sha256, size, content_type, name, created_by, created_at FROM magpie.blobs WHERE id = $1", id).
		Scan(&out.SHA256, &size, &out.ContentType, &out.Name, &out.CreatedBy, &out.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, fmt.Errorf("%w: no blob %s", api.ErrNotFound, ids.Hex(id))
	}
	out.Size = uint64(size)
	return out, err
}

// Delete implements blobs.Storage.
func (s Storage) Delete(ctx context.Context, id [16]byte, last func(sum []byte)) (bool, error) {
	found := false
	err := dbtx.Begin(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var sum []byte
		if err := tx.QueryRow(ctx, "SELECT sha256 FROM magpie.blobs WHERE id = $1", id).Scan(&sum); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if err := lock(ctx, tx, sum); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "DELETE FROM magpie.blobs WHERE id = $1", id)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		found = true
		var others bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM magpie.blobs WHERE sha256 = $1)", sum).Scan(&others); err != nil {
			return err
		}
		if !others {
			last(sum)
		}
		return nil
	})
	return found, err
}

// WithSHA256 implements blobs.Storage.
func (s Storage) WithSHA256(ctx context.Context, sum []byte) ([][16]byte, error) {
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, "SELECT id FROM magpie.blobs WHERE sha256 = $1 ORDER BY created_at, id", sum)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[[16]byte])
}

// List implements blobs.Storage: every blob's record, oldest first.
func (s Storage) List(ctx context.Context) ([]blobs.Blob, error) {
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, `SELECT id, sha256, size, content_type, name, created_by, created_at
		FROM magpie.blobs ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []blobs.Blob
	for rows.Next() {
		var b blobs.Blob
		var size int64
		if err := rows.Scan(&b.ID, &b.SHA256, &size, &b.ContentType, &b.Name, &b.CreatedBy, &b.CreatedAt); err != nil {
			return nil, err
		}
		b.Size = uint64(size)
		out = append(out, b)
	}
	return out, rows.Err()
}

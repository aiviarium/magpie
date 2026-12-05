// Package apps is apps.Storage on Postgres: the table magpie.apps.
package apps

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/apps"
	"github.com/aiviarium/magpie/pg/dbtx"
)

// Storage keeps the apps' records in pool.
type Storage struct{ Pool *pgxpool.Pool }

var _ apps.Storage = Storage{}

// Put implements apps.Storage.
func (s Storage) Put(ctx context.Context, r apps.Record) error {
	_, err := dbtx.On(ctx, s.Pool).Exec(ctx, `INSERT INTO magpie.apps (namespace, version, declared_by) VALUES ($1, $2, $3)
		ON CONFLICT (namespace) DO UPDATE SET version = EXCLUDED.version, declared_by = EXCLUDED.declared_by, declared_at = now()`,
		r.Namespace, r.Version, r.DeclaredBy)
	return err
}

const columns = "namespace, version, declared_by, declared_at"

func scan(r pgx.Row) (apps.Record, error) {
	var x apps.Record
	return x, r.Scan(&x.Namespace, &x.Version, &x.DeclaredBy, &x.DeclaredAt)
}

// Get implements apps.Storage.
func (s Storage) Get(ctx context.Context, ns string) (apps.Record, error) {
	r, err := scan(dbtx.On(ctx, s.Pool).QueryRow(ctx, "SELECT "+columns+" FROM magpie.apps WHERE namespace = $1", ns))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, fmt.Errorf("%w: no app %s", api.ErrNotFound, ns)
	}
	return r, err
}

// List implements apps.Storage.
func (s Storage) List(ctx context.Context) ([]apps.Record, error) {
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, "SELECT "+columns+" FROM magpie.apps ORDER BY namespace")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (apps.Record, error) { return scan(r) })
}

// Delete implements apps.Storage.
func (s Storage) Delete(ctx context.Context, ns string) (bool, error) {
	tag, err := dbtx.On(ctx, s.Pool).Exec(ctx, "DELETE FROM magpie.apps WHERE namespace = $1", ns)
	return tag.RowsAffected() > 0, err
}

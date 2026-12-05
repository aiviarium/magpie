// Package settings is settings.Storage on Postgres: the tables
// magpie.setting_decls and magpie.setting_values.
package settings

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/pg/dbtx"
	"github.com/aiviarium/magpie/settings"
)

// Storage keeps the settings in pool.
type Storage struct{ Pool *pgxpool.Pool }

var _ settings.Storage = Storage{}

// SetDeclarations implements settings.Storage.
func (s Storage) SetDeclarations(ctx context.Context, app string, decls map[string][]byte) error {
	return dbtx.Begin(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM magpie.setting_decls WHERE namespace = $1", app); err != nil {
			return err
		}
		for k, b := range decls {
			if _, err := tx.Exec(ctx, "INSERT INTO magpie.setting_decls (namespace, key, decl) VALUES ($1, $2, $3)", app, k, b); err != nil {
				return err
			}
		}
		return nil
	})
}

// ForgetDeclarations implements settings.Storage.
func (s Storage) ForgetDeclarations(ctx context.Context, app string, purge bool) error {
	return dbtx.Begin(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM magpie.setting_decls WHERE namespace = $1", app); err != nil || !purge {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM magpie.setting_values WHERE namespace = $1", app)
		return err
	})
}

// Declarations implements settings.Storage.
func (s Storage) Declarations(ctx context.Context, namespace string) ([][]byte, error) {
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, "SELECT decl FROM magpie.setting_decls WHERE namespace = $1 ORDER BY key", namespace)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[[]byte])
}

// DeclarationCounts implements settings.Storage.
func (s Storage) DeclarationCounts(ctx context.Context) (map[string]int, error) {
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, "SELECT namespace, count(*) FROM magpie.setting_decls GROUP BY namespace")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var ns string
		var n int
		if err := rows.Scan(&ns, &n); err != nil {
			return nil, err
		}
		out[ns] = n
	}
	return out, rows.Err()
}

// PutValue implements settings.Storage.
func (s Storage) PutValue(ctx context.Context, namespace, key string, scope settings.Scope, subject string, v settings.Stored, by string) error {
	_, err := dbtx.On(ctx, s.Pool).Exec(ctx, `INSERT INTO magpie.setting_values (namespace, key, scope, subject, value, sealed, locked, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (namespace, key, scope, subject)
		DO UPDATE SET value = EXCLUDED.value, sealed = EXCLUDED.sealed, locked = EXCLUDED.locked, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		namespace, key, string(scope), subject, v.Value, v.Sealed, v.Locked, by)
	return err
}

// DeleteValue implements settings.Storage.
func (s Storage) DeleteValue(ctx context.Context, namespace, key string, scope settings.Scope, subject string) (bool, error) {
	tag, err := dbtx.On(ctx, s.Pool).Exec(ctx, `DELETE FROM magpie.setting_values WHERE namespace = $1 AND key = $2 AND scope = $3 AND subject = $4`,
		namespace, key, string(scope), subject)
	return tag.RowsAffected() > 0, err
}

// Values implements settings.Storage.
func (s Storage) Values(ctx context.Context, namespace string, key *string, layers []settings.At) (map[string]map[string]settings.Stored, error) {
	scopes, subjects := make([]string, len(layers)), make([]string, len(layers))
	for i, a := range layers {
		scopes[i], subjects[i] = string(a.Scope), a.Subject()
	}
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, `SELECT v.key, v.scope, v.subject, v.value, v.sealed, v.locked
		FROM magpie.setting_values v JOIN unnest($3::text[], $4::text[]) AS c(scope, subject) ON v.scope = c.scope AND v.subject = c.subject
		WHERE v.namespace = $1 AND ($2::text IS NULL OR v.key = $2)`, namespace, key, scopes, subjects)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]settings.Stored{}
	for rows.Next() {
		var k, sc, subj string
		var r settings.Stored
		if err := rows.Scan(&k, &sc, &subj, &r.Value, &r.Sealed, &r.Locked); err != nil {
			return nil, err
		}
		if out[k] == nil {
			out[k] = map[string]settings.Stored{}
		}
		out[k][sc+"|"+subj] = r
	}
	return out, rows.Err()
}

// Ancestors implements settings.Storage.
func (s Storage) Ancestors(ctx context.Context, id [16]byte) ([][16]byte, error) {
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, `WITH RECURSIVE up(id, parent, depth) AS (
			SELECT id, parent, 0 FROM magpie.spaces WHERE id = $1
			UNION ALL
			SELECT s.id, s.parent, up.depth + 1 FROM magpie.spaces s JOIN up ON s.id = up.parent WHERE up.depth < 32
		) SELECT id FROM up ORDER BY depth DESC`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[[16]byte])
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/dyn"
)

// ---- storage

type storage struct{ s *Store }

func checkStorageKey(k api.StorageKey) error {
	switch k.Scope {
	case api.StorageGlobal:
		if k.Owner != "" {
			return fmt.Errorf("a global value has no owner: %w", api.ErrInvalid)
		}
	case api.StorageSpace, api.StorageUser:
		if k.Owner == "" {
			return fmt.Errorf("a %s value names its owner: %w", k.Scope, api.ErrInvalid)
		}
	default:
		return fmt.Errorf("scope %q is global, space or user: %w", k.Scope, api.ErrInvalid)
	}
	if k.Namespace == "" || len(k.Key) == 0 || len(k.Key) > 500 {
		return fmt.Errorf("a stored value has a namespace and a key of 1 to 500 bytes: %w", api.ErrInvalid)
	}
	return nil
}

func scanEntry(row scanner) (api.Entry, error) {
	var e api.Entry
	var v string
	var rev, atn int64
	if err := row.Scan(&e.Key, &v, &rev, &atn); err != nil {
		return e, err
	}
	e.Revision, e.UpdatedAt = uint64(rev), at(atn)
	var err error
	e.Value, err = dyn.Unmarshal([]byte(v))
	return e, err
}

func (x storage) Get(ctx context.Context, k api.StorageKey) (*api.Entry, error) {
	if err := checkStorageKey(k); err != nil {
		return nil, err
	}
	e, err := scanEntry(x.s.w.QueryRowContext(ctx, `SELECT key, value, revision, updated_at FROM storage
		WHERE namespace = ? AND scope = ? AND owner = ? AND key = ?`, k.Namespace, string(k.Scope), k.Owner, k.Key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func (x storage) Set(ctx context.Context, k api.StorageKey, v api.Value, ifRevision *uint64) (uint64, error) {
	if err := checkStorageKey(k); err != nil {
		return 0, err
	}
	val, err := valueArg(v)
	if err != nil {
		return 0, err
	}
	if len(val) > 1<<20 {
		return 0, fmt.Errorf("a stored value is at most 1 MiB: %w", api.ErrInvalid)
	}
	nowm := now()
	if ifRevision == nil {
		var rev int64
		err = x.s.w.QueryRowContext(ctx, `INSERT INTO storage (namespace, scope, owner, key, value, revision, updated_at)
			VALUES (?, ?, ?, ?, ?, 1, ?)
			ON CONFLICT (namespace, scope, owner, key) DO UPDATE SET value = EXCLUDED.value, revision = storage.revision + 1, updated_at = EXCLUDED.updated_at
			RETURNING revision`, k.Namespace, string(k.Scope), k.Owner, k.Key, val, nowm).Scan(&rev)
		return uint64(rev), err
	}
	if *ifRevision == 0 {
		var rev int64
		err = x.s.w.QueryRowContext(ctx, `INSERT INTO storage (namespace, scope, owner, key, value, revision, updated_at)
			VALUES (?, ?, ?, ?, ?, 1, ?) ON CONFLICT DO NOTHING RETURNING revision`,
			k.Namespace, string(k.Scope), k.Owner, k.Key, val, nowm).Scan(&rev)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("%s is not at revision %d: %w", k.Key, *ifRevision, api.ErrConflict)
		}
		return uint64(rev), err
	}
	var rev int64
	err = x.s.w.QueryRowContext(ctx, `UPDATE storage SET value = ?, revision = revision + 1, updated_at = ?
		WHERE namespace = ? AND scope = ? AND owner = ? AND key = ? AND revision = ? RETURNING revision`,
		val, nowm, k.Namespace, string(k.Scope), k.Owner, k.Key, int64(*ifRevision)).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%s is not at revision %d: %w", k.Key, *ifRevision, api.ErrConflict)
	}
	return uint64(rev), err
}

func (x storage) Delete(ctx context.Context, k api.StorageKey, ifRevision *uint64) (bool, error) {
	if err := checkStorageKey(k); err != nil {
		return false, err
	}
	where := "namespace = ? AND scope = ? AND owner = ? AND key = ?"
	args := []any{k.Namespace, string(k.Scope), k.Owner, k.Key}
	if ifRevision != nil {
		where += " AND revision = ?"
		args = append(args, int64(*ifRevision))
	}
	var rev int64
	err := x.s.w.QueryRowContext(ctx, "SELECT revision FROM storage WHERE "+where, args...).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		if ifRevision == nil || *ifRevision == 0 {
			return false, nil
		}
		return false, fmt.Errorf("%s is not at revision %d: %w", k.Key, *ifRevision, api.ErrConflict)
	}
	if err != nil {
		return false, err
	}
	t, err := x.s.w.ExecContext(ctx, "DELETE FROM storage WHERE "+where, args...)
	if err != nil {
		return false, err
	}
	n, _ := t.RowsAffected()
	if n == 0 {
		return false, fmt.Errorf("%s is at revision %d, not %d: %w", k.Key, rev, *ifRevision, api.ErrConflict)
	}
	return true, nil
}

func (x storage) List(ctx context.Context, l api.StorageList) ([]api.Entry, string, error) {
	if err := checkStorageKey(api.StorageKey{Namespace: l.Namespace, Scope: l.Scope, Owner: l.Owner, Key: "-"}); err != nil {
		return nil, "", err
	}
	limit := l.Limit
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	rows, err := x.s.w.QueryContext(ctx, `SELECT key, value, revision, updated_at FROM storage
		WHERE namespace = ? AND scope = ? AND owner = ? AND substr(key, 1, length(?)) = ? AND key > ?
		ORDER BY key LIMIT ?`, l.Namespace, string(l.Scope), l.Owner, l.Prefix, l.Prefix, l.After, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var es []api.Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, "", err
		}
		es = append(es, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(es) > limit {
		es = es[:limit]
		next = es[limit-1].Key
	}
	return es, next, nil
}

// ---- secrets

type secrets struct{ s *Store }

func checkSecret(k api.SecretKey) error {
	if k.Namespace == "" {
		return fmt.Errorf("a secret has a namespace: %w", api.ErrInvalid)
	}
	return checkSecretName(k.Name)
}

func checkSecretName(name string) error {
	if name == "" || len(name) > 200 || strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("a secret's name is 1 to 200 characters, without control characters: %w", api.ErrInvalid)
	}
	return nil
}

// A sealed value is bound to its row: a copy in another row does not open.
func secretContext(k api.SecretKey) string {
	return "secrets/" + k.Namespace + "/" + k.Owner + "/" + k.Name
}

func (x secrets) Set(ctx context.Context, k api.SecretKey, value []byte, by string) error {
	if err := checkSecret(k); err != nil {
		return err
	}
	if len(value) > api.MaxSecret {
		return fmt.Errorf("a secret is at most 64 KiB: %w", api.ErrInvalid)
	}
	_, err := x.s.w.ExecContext(ctx, `INSERT INTO secrets (namespace, owner, name, sealed, updated_by, updated_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (namespace, owner, name) DO UPDATE SET sealed = EXCLUDED.sealed, updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at`,
		k.Namespace, k.Owner, k.Name, x.s.o.Key.Seal(value, secretContext(k)), by, now())
	return err
}

func (x secrets) Get(ctx context.Context, k api.SecretKey) ([]byte, error) {
	var sealed []byte
	err := x.s.w.QueryRowContext(ctx, "SELECT sealed FROM secrets WHERE namespace = ? AND owner = ? AND name = ?",
		k.Namespace, k.Owner, k.Name).Scan(&sealed)
	if err != nil {
		return nil, notFound(err, "secret "+k.Namespace+"/"+k.Name)
	}
	return x.s.o.Key.Open(sealed, secretContext(k))
}

func (x secrets) List(ctx context.Context, q api.SecretQuery) ([]api.SecretInfo, error) {
	where := "1 = 1"
	var args []any
	if q.Namespace != "" {
		where += " AND namespace = ?"
		args = append(args, q.Namespace)
	}
	if q.Owners != nil {
		if len(q.Owners) == 0 {
			return []api.SecretInfo{}, nil
		}
		where += " AND owner IN (" + inClause(len(q.Owners)) + ")"
		for _, o := range q.Owners {
			args = append(args, o)
		}
	}
	rows, err := x.s.w.QueryContext(ctx, "SELECT namespace, owner, name, updated_at, updated_by FROM secrets WHERE "+where+
		" ORDER BY namespace, name, owner", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.SecretInfo{}
	for rows.Next() {
		var i api.SecretInfo
		var atn int64
		if err := rows.Scan(&i.Key.Namespace, &i.Key.Owner, &i.Key.Name, &atn, &i.UpdatedBy); err != nil {
			return nil, err
		}
		i.UpdatedAt = at(atn)
		out = append(out, i)
	}
	return out, rows.Err()
}

func (x secrets) Delete(ctx context.Context, k api.SecretKey) (bool, error) {
	t, err := x.s.w.ExecContext(ctx, "DELETE FROM secrets WHERE namespace = ? AND owner = ? AND name = ?", k.Namespace, k.Owner, k.Name)
	if err != nil {
		return false, err
	}
	n, _ := t.RowsAffected()
	return n > 0, nil
}

func (x secrets) Rename(ctx context.Context, k api.SecretKey, name, by string) error {
	if err := checkSecretName(name); err != nil {
		return err
	}
	v, err := x.Get(ctx, k)
	if err != nil {
		return err
	}
	to := k
	to.Name = name
	_, err = x.s.w.ExecContext(ctx, `UPDATE secrets SET name = ?, sealed = ?, updated_by = ?, updated_at = ?
		WHERE namespace = ? AND owner = ? AND name = ?`, name, x.s.o.Key.Seal(v, secretContext(to)), by, now(), k.Namespace, k.Owner, k.Name)
	if IsUnique(err) {
		return fmt.Errorf("there is a secret %s already: %w", name, api.ErrExists)
	}
	return err
}

// Package secrets keeps the namespaced secrets of rookery.secrets: a
// namespace's global ones (a plugin's, or rookery's) and each person's
// own, sealed at rest under the server's key. Values come back only from
// Get; List names them.
//
// The domain's sealed values (api.Secrets, the table rookery.secrets) are
// kept apart: those are Rookery's own credentials, such as the hub's, and
// no caller of rookery.secrets reaches them.
//
// Who may read or write which is the facet's to decide.
package secrets

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/seal"
)

// MaxValue is the largest secret.
const MaxValue = 64 << 10

// Key names a secret: its namespace, its name, and its owner, "" for the
// namespace's global one or the person's principal for theirs.
type Key struct {
	Namespace string
	Name      string
	Owner     string
}

// Global reports whether the secret is the namespace's.
func (k Key) Global() bool { return k.Owner == "" }

// Info is a secret without its value.
type Info struct {
	Key       Key
	UpdatedAt time.Time
	UpdatedBy string
}

// Query selects secrets. Zero fields select everything.
type Query struct {
	Namespace string
	// Owners are the owners to list: "" for the global ones, principals
	// for people's. Nil lists every owner.
	Owners []string
}

// Secrets are the namespaced secrets.
type Secrets struct {
	pool *pgxpool.Pool
	key  *seal.Key
}

// New makes Secrets.
func New(pool *pgxpool.Pool, key *seal.Key) (*Secrets, error) {
	if pool == nil || key == nil {
		return nil, errors.New("secrets: a pool and a sealing key are required")
	}
	return &Secrets{pool: pool, key: key}, nil
}

// CheckName checks a secret's name.
func CheckName(name string) error {
	if name == "" || len(name) > 200 || strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("%w: a secret's name is 1 to 200 characters, without control characters", api.ErrInvalid)
	}
	return nil
}

func check(k Key) error {
	if k.Namespace == "" {
		return fmt.Errorf("%w: a secret has a namespace", api.ErrInvalid)
	}
	return CheckName(k.Name)
}

// The sealed value names its row by namespace and owner but not by name, so
// a rename keeps it.
func context_(k Key) string { return "ns-secrets/" + k.Namespace + "/" + k.Owner }

// Set sets a secret, new or changed.
func (s *Secrets) Set(ctx context.Context, k Key, value []byte, by string) error {
	if err := check(k); err != nil {
		return err
	}
	if len(value) > MaxValue {
		return fmt.Errorf("%w: a secret is at most 64 KiB", api.ErrInvalid)
	}
	_, err := dbtx.On(ctx, s.pool).Exec(ctx, `INSERT INTO rookery.ns_secrets (namespace, owner, name, sealed, updated_by) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (namespace, owner, name) DO UPDATE SET sealed = EXCLUDED.sealed, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		k.Namespace, k.Owner, k.Name, s.key.Seal(value, context_(k)), by)
	return err
}

// Get opens a secret.
func (s *Secrets) Get(ctx context.Context, k Key) ([]byte, error) {
	var sealed []byte
	err := dbtx.On(ctx, s.pool).QueryRow(ctx, "SELECT sealed FROM rookery.ns_secrets WHERE namespace = $1 AND owner = $2 AND name = $3",
		k.Namespace, k.Owner, k.Name).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: no secret %s", api.ErrNotFound, k.Name)
	}
	if err != nil {
		return nil, err
	}
	v, err := s.key.Open(sealed, context_(k))
	if err != nil {
		return nil, fmt.Errorf("secrets: opening %s/%s: %w", k.Namespace, k.Name, err)
	}
	return v, nil
}

// Info returns a secret's record.
func (s *Secrets) Info(ctx context.Context, k Key) (Info, error) {
	i := Info{Key: k}
	err := dbtx.On(ctx, s.pool).QueryRow(ctx, "SELECT updated_at, updated_by FROM rookery.ns_secrets WHERE namespace = $1 AND owner = $2 AND name = $3",
		k.Namespace, k.Owner, k.Name).Scan(&i.UpdatedAt, &i.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return i, fmt.Errorf("%w: no secret %s", api.ErrNotFound, k.Name)
	}
	return i, err
}

// List names secrets, by namespace, name and owner.
func (s *Secrets) List(ctx context.Context, q Query) ([]Info, error) {
	var ns *string
	if q.Namespace != "" {
		ns = &q.Namespace
	}
	rows, err := dbtx.On(ctx, s.pool).Query(ctx, `SELECT namespace, owner, name, updated_at, updated_by FROM rookery.ns_secrets
		WHERE ($1::text IS NULL OR namespace = $1) AND ($2::text[] IS NULL OR owner = ANY ($2))
		ORDER BY namespace, name, owner`, ns, q.Owners)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Info, error) {
		var i Info
		err := r.Scan(&i.Key.Namespace, &i.Key.Owner, &i.Key.Name, &i.UpdatedAt, &i.UpdatedBy)
		return i, err
	})
}

// Delete removes a secret; it answers whether there was one.
func (s *Secrets) Delete(ctx context.Context, k Key) (bool, error) {
	tag, err := dbtx.On(ctx, s.pool).Exec(ctx, "DELETE FROM rookery.ns_secrets WHERE namespace = $1 AND owner = $2 AND name = $3", k.Namespace, k.Owner, k.Name)
	return tag.RowsAffected() > 0, err
}

// Rename gives a secret another name in the same namespace and owner.
func (s *Secrets) Rename(ctx context.Context, k Key, name string, by string) error {
	if err := CheckName(name); err != nil {
		return err
	}
	tag, err := dbtx.On(ctx, s.pool).Exec(ctx, `UPDATE rookery.ns_secrets SET name = $4, updated_by = $5, updated_at = now()
		WHERE namespace = $1 AND owner = $2 AND name = $3`, k.Namespace, k.Owner, k.Name, name, by)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return fmt.Errorf("%w: there is a secret %s already", api.ErrExists, name)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: no secret %s", api.ErrNotFound, k.Name)
	}
	return nil
}

// Forget removes every secret of a namespace, as when a plugin is purged.
func (s *Secrets) Forget(ctx context.Context, namespace string) error {
	_, err := dbtx.On(ctx, s.pool).Exec(ctx, "DELETE FROM rookery.ns_secrets WHERE namespace = $1", namespace)
	return err
}

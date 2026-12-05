// Package entities is entities.Storage on Postgres: magpie.entities with
// its full-text index, magpie.refs and magpie.entity_aliases.
package entities

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/entities"
	"github.com/aiviarium/magpie/pg/dbtx"
)

// Storage keeps the index in pool.
type Storage struct{ Pool *pgxpool.Pool }

var _ entities.Storage = Storage{}

// Put implements entities.Storage.
func (s Storage) Put(ctx context.Context, namespace string, x entities.Entity, text string, refs []string) (time.Time, error) {
	var updated time.Time
	err := dbtx.Begin(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var have string
		err := tx.QueryRow(ctx, "SELECT namespace FROM magpie.entities WHERE uri = $1 FOR UPDATE", x.URI).Scan(&have)
		if err == nil && namespace != "" && have != x.Namespace {
			return fmt.Errorf("%w: %s is %s's entity", api.ErrDenied, x.URI, have)
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var space any
		if x.Space != nil {
			space = *x.Space
		}
		if err := tx.QueryRow(ctx, `INSERT INTO magpie.entities (scheme, id, namespace, title, subtitle, icon, space_id, parent, private, owner, search_text, search, updated_at)
			VALUES ($1, $2, $3, $4, nullif($5, ''), nullif($6, ''), $7, nullif($8, ''), $9, nullif($10, ''), $11,
			  setweight(to_tsvector('simple', $4), 'A') || setweight(to_tsvector('simple', $5), 'B') || setweight(to_tsvector('simple', $11), 'C'), now())
			ON CONFLICT (scheme, id) DO UPDATE SET namespace = EXCLUDED.namespace, title = EXCLUDED.title, subtitle = EXCLUDED.subtitle,
			  icon = EXCLUDED.icon, space_id = EXCLUDED.space_id, parent = EXCLUDED.parent, private = EXCLUDED.private, owner = EXCLUDED.owner,
			  search_text = EXCLUDED.search_text, search = EXCLUDED.search, updated_at = now()
			RETURNING updated_at`,
			x.Scheme, x.ID, x.Namespace, x.Title, x.Subtitle, x.Icon, space, x.Parent, x.Private, x.Owner, text).Scan(&updated); err != nil {
			return err
		}
		return setRefs(ctx, tx, x.URI, "", refs)
	})
	return updated, err
}

func setRefs(ctx context.Context, tx pgx.Tx, src, field string, targets []string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM magpie.refs WHERE src = $1 AND field = $2 AND NOT (dst = ANY ($3))", src, field, targets); err != nil {
		return err
	}
	for _, t := range targets {
		if _, err := tx.Exec(ctx, "INSERT INTO magpie.refs (src, field, dst) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", src, field, t); err != nil {
			return err
		}
	}
	return nil
}

// SetRefs implements entities.Storage.
func (s Storage) SetRefs(ctx context.Context, src, field string, targets []string) error {
	return dbtx.Begin(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error { return setRefs(ctx, tx, src, field, targets) })
}

// Namespace implements entities.Storage.
func (s Storage) Namespace(ctx context.Context, uri string) (string, bool, error) {
	var have string
	err := dbtx.On(ctx, s.Pool).QueryRow(ctx, "SELECT namespace FROM magpie.entities WHERE uri = $1", uri).Scan(&have)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return have, err == nil, err
}

// Delete implements entities.Storage.
func (s Storage) Delete(ctx context.Context, uri string) error {
	return dbtx.Begin(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM magpie.entities WHERE uri = $1", uri); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM magpie.refs WHERE src = $1", uri)
		return err
	})
}

// PutAlias implements entities.Storage.
func (s Storage) PutAlias(ctx context.Context, uri, target, namespace string) error {
	_, err := dbtx.On(ctx, s.Pool).Exec(ctx, `INSERT INTO magpie.entity_aliases (uri, target, namespace) VALUES ($1, $2, $3)
		ON CONFLICT (uri) DO UPDATE SET target = EXCLUDED.target, namespace = EXCLUDED.namespace, created_at = now()`, uri, target, namespace)
	return err
}

// Aliases implements entities.Storage.
func (s Storage) Aliases(ctx context.Context, uris []string) (map[string]string, error) {
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, "SELECT uri, target FROM magpie.entity_aliases WHERE uri = ANY ($1)", uris)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var u, t string
		if err := rows.Scan(&u, &t); err != nil {
			return nil, err
		}
		out[u] = t
	}
	return out, rows.Err()
}

const columns = "uri, scheme, id, namespace, title, coalesce(subtitle, ''), coalesce(icon, ''), space_id, coalesce(parent, ''), private, coalesce(owner, ''), updated_at"

func fields(x *entities.Entity, space **[16]byte) []any {
	return []any{&x.URI, &x.Scheme, &x.ID, &x.Namespace, &x.Title, &x.Subtitle, &x.Icon, space, &x.Parent, &x.Private, &x.Owner, &x.UpdatedAt}
}

// Load implements entities.Storage.
func (s Storage) Load(ctx context.Context, uris []string) (map[string]entities.Entity, error) {
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, "SELECT "+columns+" FROM magpie.entities WHERE uri = ANY ($1)", uris)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]entities.Entity{}
	for rows.Next() {
		var x entities.Entity
		var space *[16]byte
		if err := rows.Scan(fields(&x, &space)...); err != nil {
			return nil, err
		}
		x.Space = space
		out[x.URI] = x
	}
	return out, rows.Err()
}

// tsQuery is a prefix query, word:* & word:*.
func tsQuery(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = w + ":*"
	}
	return strings.Join(q, " & ")
}

// Find implements entities.Storage.
func (s Storage) Find(ctx context.Context, f entities.Find) ([]entities.Found, error) {
	where := []string{"true"}
	var args []any
	arg := func(x any) string { args = append(args, x); return "$" + strconv.Itoa(len(args)) }
	score := "0::float8"
	order := "updated_at DESC, uri"
	if len(f.Words) > 0 {
		p := arg(tsQuery(f.Words))
		where = append(where, "search @@ to_tsquery('simple', "+p+")")
		if !f.NoScore {
			score = "ts_rank(search, to_tsquery('simple', " + p + "))::float8"
			order = "score DESC, updated_at DESC, uri"
		}
	}
	if len(f.Spaces) > 0 {
		where = append(where, "space_id = ANY ("+arg(f.Spaces)+")")
	}
	if len(f.Schemes) > 0 {
		where = append(where, "scheme = ANY ("+arg(f.Schemes)+")")
	}
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, "SELECT "+columns+", "+score+" AS score, "+
		"left(coalesce(nullif(search_text, ''), coalesce(subtitle, '')), 200) FROM magpie.entities WHERE "+strings.Join(where, " AND ")+
		" ORDER BY "+order+" OFFSET "+strconv.Itoa(f.Offset)+" LIMIT "+strconv.Itoa(f.Limit), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []entities.Found
	for rows.Next() {
		var x entities.Found
		var space *[16]byte
		if err := rows.Scan(append(fields(&x.Entity, &space), &x.Score, &x.Snippet)...); err != nil {
			return nil, err
		}
		x.Space = space
		out = append(out, x)
	}
	return out, rows.Err()
}

// Text implements entities.Storage.
func (s Storage) Text(ctx context.Context, uri string) (string, error) {
	var st string
	err := dbtx.On(ctx, s.Pool).QueryRow(ctx, "SELECT search_text FROM magpie.entities WHERE uri = $1", uri).Scan(&st)
	return st, err
}

// Refs implements entities.Storage.
func (s Storage) Refs(ctx context.Context, uri string, to bool) ([]entities.Ref, error) {
	q := "SELECT src, field, dst FROM magpie.refs WHERE src = $1 ORDER BY created_at, dst"
	if to {
		q = `SELECT src, field, dst FROM magpie.refs
			WHERE dst = $1 OR dst IN (SELECT uri FROM magpie.entity_aliases WHERE target = $1) ORDER BY created_at, src`
	}
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, q, uri)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (entities.Ref, error) {
		var x entities.Ref
		return x, r.Scan(&x.From, &x.Field, &x.To)
	})
}

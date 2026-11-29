package store

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

type hosts struct{ s *Store }

const hostCols = "id, name, type, labels, profile_revision, created_at, last_seen_at"

// DefaultPageLimit and MaxPageLimit bound a page of hosts.
const (
	DefaultPageLimit = 100
	MaxPageLimit     = 1000
)

func scanHost(row pgx.Row) (api.Host, error) {
	var h api.Host
	var typ string
	var labels []byte
	var rev int64
	if err := row.Scan(&h.ID, &h.Name, &typ, &labels, &rev, &h.CreatedAt, &h.LastSeenAt); err != nil {
		return h, err
	}
	h.Type = api.HostType(typ)
	h.ProfileRevision = uint64(rev)
	h.Labels = map[string]string{}
	if err := json.Unmarshal(labels, &h.Labels); err != nil {
		return h, fmt.Errorf("host %s: labels: %w", h.Name, err)
	}
	return h, nil
}

func (x hosts) List(ctx context.Context, q api.HostQuery) (api.HostPage, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultPageLimit
	}
	if limit > MaxPageLimit {
		limit = MaxPageLimit
	}
	var where []string
	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	if q.Text != "" {
		where = append(where, "strpos(lower(name), lower("+arg(q.Text)+")) > 0")
	}
	if len(q.Types) > 0 {
		ts := make([]string, len(q.Types))
		for i, t := range q.Types {
			ts[i] = string(t)
		}
		where = append(where, "type = ANY("+arg(ts)+")")
	}
	if len(q.Labels) > 0 {
		b, _ := json.Marshal(q.Labels)
		where = append(where, "labels @> "+arg(b)+"::jsonb")
	}
	if q.After != "" {
		where = append(where, "name > "+arg(q.After))
	}
	sql := "SELECT " + hostCols + " FROM rookery.hosts"
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY name LIMIT " + arg(limit+1)
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, sql, args...)
	if err != nil {
		return api.HostPage{}, err
	}
	hs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Host, error) { return scanHost(r) })
	if err != nil {
		return api.HostPage{}, err
	}
	var p api.HostPage
	if len(hs) > limit {
		hs = hs[:limit]
		p.Next = hs[limit-1].Name
	}
	p.Hosts = hs
	return p, nil
}

func (x hosts) Get(ctx context.Context, id [16]byte) (api.Host, error) {
	h, err := scanHost(dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT "+hostCols+" FROM rookery.hosts WHERE id = $1", id))
	return h, notFound(err, "host")
}

func (x hosts) GetByName(ctx context.Context, name string) (api.Host, error) {
	h, err := scanHost(dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT "+hostCols+" FROM rookery.hosts WHERE name = $1", name))
	return h, notFound(err, "host "+name)
}

func (x hosts) Create(ctx context.Context, h api.Host) (api.Host, error) {
	if h.Name == "" || !h.Type.Valid() {
		return h, fmt.Errorf("a host needs a name and a type of managed, node or workstation: %w", api.ErrInvalid)
	}
	if h.ID == ([16]byte{}) {
		h.ID = NewUUIDv7()
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = time.Now()
	}
	h.CreatedAt = h.CreatedAt.UTC().Truncate(time.Microsecond)
	if h.Labels == nil {
		h.Labels = map[string]string{}
	}
	labels, _ := json.Marshal(h.Labels)
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "INSERT INTO rookery.hosts ("+hostCols+") VALUES ($1, $2, $3, $4, $5, $6, $7)",
		h.ID, h.Name, string(h.Type), labels, int64(h.ProfileRevision), h.CreatedAt, h.LastSeenAt)
	if isUnique(err) {
		return h, fmt.Errorf("host %s: %w", h.Name, api.ErrExists)
	}
	return h, err
}

func (x hosts) Update(ctx context.Context, h api.Host) (api.Host, error) {
	if h.Name == "" {
		return h, fmt.Errorf("a host needs a name: %w", api.ErrInvalid)
	}
	if h.Labels == nil {
		h.Labels = map[string]string{}
	}
	labels, _ := json.Marshal(h.Labels)
	out, err := scanHost(dbtx.On(ctx, x.s.pool).QueryRow(ctx, "UPDATE rookery.hosts SET name = $2, labels = $3 WHERE id = $1 RETURNING "+hostCols,
		h.ID, h.Name, labels))
	if isUnique(err) {
		return h, fmt.Errorf("host %s: %w", h.Name, api.ErrExists)
	}
	return out, notFound(err, "host")
}

func (x hosts) Remove(ctx context.Context, id [16]byte) error {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM rookery.hosts WHERE id = $1", id)
	if err == nil && t.RowsAffected() == 0 {
		return fmt.Errorf("host: %w", api.ErrNotFound)
	}
	return err
}

func (x hosts) Seen(ctx context.Context, seen map[[16]byte]time.Time) (int, error) {
	if len(seen) == 0 {
		return 0, nil
	}
	idl := make([][16]byte, 0, len(seen))
	ats := make([]time.Time, 0, len(seen))
	for id, at := range seen {
		idl = append(idl, id)
		ats = append(ats, at)
	}
	// Look first: the hosts trigger tells the hub controller of every
	// statement, so a time that changes nothing writes nothing.
	var due bool
	if err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rookery.hosts h JOIN unnest($1::uuid[], $2::timestamptz[]) AS t(id, at)
		ON h.id = t.id WHERE h.last_seen_at IS NULL OR h.last_seen_at < t.at)`, idl, ats).Scan(&due); err != nil || !due {
		return 0, err
	}
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, `UPDATE rookery.hosts h SET last_seen_at = t.at FROM unnest($1::uuid[], $2::timestamptz[]) AS t(id, at)
		WHERE h.id = t.id AND (h.last_seen_at IS NULL OR h.last_seen_at < t.at)`, idl, ats)
	if err != nil {
		return 0, err
	}
	return int(t.RowsAffected()), nil
}

// NewUUIDv7 returns a UUIDv7 (RFC 9562): the time in milliseconds, then
// random bits.
func NewUUIDv7() [16]byte {
	var u [16]byte
	if _, err := rand.Read(u[:]); err != nil {
		panic(err)
	}
	ms := uint64(time.Now().UnixMilli())
	for i := 0; i < 6; i++ {
		u[i] = byte(ms >> (40 - 8*i))
	}
	u[6] = u[6]&0x0f | 0x70
	u[8] = u[8]&0x3f | 0x80
	return u
}

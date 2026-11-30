package store

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

// Mesh implements api.Platform.
func (s *Store) Mesh() api.Mesh { return meshStore{s} }

type meshStore struct{ s *Store }

func scanAddr(row pgx.Row) (api.MeshAddress, error) {
	var a api.MeshAddress
	var p netip.Prefix
	var kind string
	if err := row.Scan(&p, &kind, &a.Owner.ID, &a.CreatedAt); err != nil {
		return a, err
	}
	a.Address, a.Owner.Kind = p.Addr(), api.MeshOwnerKind(kind)
	return a, nil
}

const addrCols = "address, owner_kind, owner_id, created_at"

func (x meshStore) Address(ctx context.Context, owner api.MeshOwner) (api.MeshAddress, error) {
	a, err := scanAddr(dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT "+addrCols+" FROM rookery.mesh_addresses WHERE owner_kind = $1 AND owner_id = $2",
		string(owner.Kind), owner.ID))
	return a, notFound(err, "the address of "+string(owner.Kind)+" "+owner.ID)
}

// Allocate finds the lowest free address with one query and inserts it;
// a concurrent allocation that took it first makes it try again.
func (x meshStore) Allocate(ctx context.Context, owner api.MeshOwner, r api.MeshRange) (api.MeshAddress, error) {
	if a, err := x.Address(ctx, owner); err == nil {
		return a, nil
	} else if !errors.Is(err, api.ErrNotFound) {
		return a, err
	}
	if !r.First.IsValid() || !r.Last.IsValid() || r.Last.Less(r.First) || r.First.Is4() != r.Last.Is4() {
		return api.MeshAddress{}, fmt.Errorf("the range %v-%v: %w", r.First, r.Last, api.ErrInvalid)
	}
	for range 8 {
		var free netip.Prefix
		err := dbtx.On(ctx, x.s.pool).QueryRow(ctx, `SELECT $1::inet + g FROM generate_series(0::bigint, ($2::inet - $1::inet)) g
			WHERE NOT EXISTS (SELECT 1 FROM rookery.mesh_addresses m WHERE m.address = $1::inet + g) ORDER BY g LIMIT 1`,
			r.First.String(), r.Last.String()).Scan(&free)
		if errors.Is(err, pgx.ErrNoRows) {
			return api.MeshAddress{}, fmt.Errorf("%v-%v: %w", r.First, r.Last, api.ErrFull)
		}
		if err != nil {
			return api.MeshAddress{}, err
		}
		a, err := scanAddr(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `INSERT INTO rookery.mesh_addresses (address, owner_kind, owner_id) VALUES ($1::inet, $2, $3)
			RETURNING `+addrCols, free.Addr().String(), string(owner.Kind), owner.ID))
		if err == nil {
			return a, nil
		}
		if !isUnique(err) {
			if isCheck(err) {
				return a, fmt.Errorf("owner %s %s: %w", owner.Kind, owner.ID, api.ErrInvalid)
			}
			return a, err
		}
		// The address, or the owner, was taken meanwhile.
		if a, err := x.Address(ctx, owner); err == nil {
			return a, nil
		}
	}
	return api.MeshAddress{}, errors.New("store: could not allocate an address after 8 tries")
}

func (x meshStore) Release(ctx context.Context, owner api.MeshOwner) error {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM rookery.mesh_addresses WHERE owner_kind = $1 AND owner_id = $2", string(owner.Kind), owner.ID)
	if err == nil && t.RowsAffected() == 0 {
		return fmt.Errorf("the address of %s %s: %w", owner.Kind, owner.ID, api.ErrNotFound)
	}
	return err
}

func (x meshStore) Addresses(ctx context.Context) ([]api.MeshAddress, error) {
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, "SELECT "+addrCols+" FROM rookery.mesh_addresses ORDER BY address")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.MeshAddress, error) { return scanAddr(r) })
}

const certCols = "fingerprint, owner_kind, owner_id, principal, name, address, groups, ca, not_before, not_after, revoked_at, revoked_by, reason"

func scanCert(row pgx.Row) (api.MeshCertificate, error) {
	var c api.MeshCertificate
	var kind string
	var p netip.Prefix
	if err := row.Scan(&c.Fingerprint, &kind, &c.Owner.ID, &c.Principal, &c.Name, &p, &c.Groups, &c.CA,
		&c.NotBefore, &c.NotAfter, &c.RevokedAt, &c.RevokedBy, &c.Reason); err != nil {
		return c, err
	}
	c.Owner.Kind, c.Address = api.MeshOwnerKind(kind), p.Addr()
	if c.Groups == nil {
		c.Groups = []string{}
	}
	return c, nil
}

func (x meshStore) PutCertificate(ctx context.Context, c api.MeshCertificate) error {
	if c.Fingerprint == "" || c.Owner.Kind == "" || !c.Address.IsValid() {
		return fmt.Errorf("a certificate needs a fingerprint, an owner and an address: %w", api.ErrInvalid)
	}
	groups := c.Groups
	if groups == nil {
		groups = []string{}
	}
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "INSERT INTO rookery.mesh_certificates ("+certCols+") VALUES ($1, $2, $3, $4, $5, $6::inet, $7, $8, $9, $10, $11, $12, $13)",
		c.Fingerprint, string(c.Owner.Kind), c.Owner.ID, c.Principal, c.Name, c.Address.String(), groups, c.CA,
		c.NotBefore, c.NotAfter, c.RevokedAt, c.RevokedBy, c.Reason)
	switch {
	case isUnique(err):
		return fmt.Errorf("certificate %s: %w", c.Fingerprint, api.ErrExists)
	case isCheck(err):
		return fmt.Errorf("certificate %s: %w", c.Fingerprint, api.ErrInvalid)
	}
	return err
}

func (x meshStore) Certificate(ctx context.Context, fp string) (api.MeshCertificate, error) {
	c, err := scanCert(dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT "+certCols+" FROM rookery.mesh_certificates WHERE fingerprint = $1", fp))
	return c, notFound(err, "certificate "+fp)
}

func (x meshStore) Certificates(ctx context.Context, q api.MeshCertQuery) (api.MeshCertPage, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultPageLimit
	}
	if limit > MaxPageLimit {
		limit = MaxPageLimit
	}
	now := q.Now
	if now.IsZero() {
		now = time.Now()
	}
	var where []string
	var args []any
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	if q.Owner != nil {
		where = append(where, "owner_kind = "+arg(string(q.Owner.Kind))+" AND owner_id = "+arg(q.Owner.ID))
	}
	if q.Principal != "" {
		where = append(where, "principal = "+arg(q.Principal))
	}
	if !q.Since.IsZero() {
		where = append(where, "not_before >= "+arg(q.Since))
	}
	if !q.Expired {
		where = append(where, "not_after > "+arg(now))
	}
	if q.After != "" {
		ns, fp, ok := strings.Cut(q.After, "/")
		n, err := strconv.ParseInt(ns, 10, 64)
		if !ok || err != nil {
			return api.MeshCertPage{}, fmt.Errorf("the cursor %q: %w", q.After, api.ErrInvalid)
		}
		where = append(where, "(not_before, fingerprint) < ("+arg(time.Unix(0, n))+", "+arg(fp)+")")
	}
	sql := "SELECT " + certCols + " FROM rookery.mesh_certificates"
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	sql += " ORDER BY not_before DESC, fingerprint DESC LIMIT " + arg(limit+1)
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, sql, args...)
	if err != nil {
		return api.MeshCertPage{}, err
	}
	cs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.MeshCertificate, error) { return scanCert(r) })
	if err != nil {
		return api.MeshCertPage{}, err
	}
	var pg api.MeshCertPage
	if len(cs) > limit {
		cs = cs[:limit]
		last := cs[limit-1]
		pg.Next = strconv.FormatInt(last.NotBefore.UnixNano(), 10) + "/" + last.Fingerprint
	}
	pg.Certificates = cs
	return pg, nil
}

func (x meshStore) Claim(ctx context.Context, fp, principal string) (api.MeshCertificate, error) {
	c, err := scanCert(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `UPDATE rookery.mesh_certificates SET principal = $2
		WHERE fingerprint = $1 AND principal IN ('', $2) RETURNING `+certCols, fp, principal))
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gerr := x.Certificate(ctx, fp); gerr != nil {
			return c, gerr
		}
		return c, fmt.Errorf("certificate %s is another's: %w", fp, api.ErrExists)
	}
	return c, err
}

func (x meshStore) Revoke(ctx context.Context, fps []string, at time.Time, by, reason string) ([]api.MeshCertificate, error) {
	if len(fps) == 0 {
		return nil, nil
	}
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, `UPDATE rookery.mesh_certificates SET revoked_at = $2, revoked_by = $3, reason = $4
		WHERE fingerprint = ANY($1) AND revoked_at IS NULL RETURNING `+certCols, fps, at, by, reason)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.MeshCertificate, error) { return scanCert(r) })
}

func (x meshStore) PruneCertificates(ctx context.Context, before time.Time) (int, error) {
	tag, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM rookery.mesh_certificates WHERE not_after < $1", before)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func (x meshStore) Blocklist(ctx context.Context, now time.Time) ([]api.MeshCertificate, error) {
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, "SELECT "+certCols+" FROM rookery.mesh_certificates WHERE revoked_at IS NOT NULL AND not_after > $1 ORDER BY fingerprint", now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.MeshCertificate, error) { return scanCert(r) })
}

const inviteCols = "id, token_hash, kind, label, host, created_at, created_by, expires_at, uses, fingerprint"

func scanInvite(row pgx.Row) (api.MeshInvite, error) {
	var i api.MeshInvite
	var host *[16]byte
	if err := row.Scan(&i.ID, &i.TokenHash, &i.Kind, &i.Label, &host, &i.CreatedAt, &i.CreatedBy, &i.ExpiresAt, &i.Uses, &i.Fingerprint); err != nil {
		return i, err
	}
	i.Host = host
	return i, nil
}

func (x meshStore) PutInvite(ctx context.Context, inv api.MeshInvite) error {
	if len(inv.TokenHash) == 0 || inv.Uses < 0 {
		return fmt.Errorf("an invite needs a token hash and uses: %w", api.ErrInvalid)
	}
	if inv.CreatedAt.IsZero() {
		inv.CreatedAt = time.Now()
	}
	_, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "INSERT INTO rookery.mesh_invites ("+inviteCols+") VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
		inv.ID, inv.TokenHash, inv.Kind, inv.Label, inv.Host, inv.CreatedAt, inv.CreatedBy, inv.ExpiresAt, inv.Uses, inv.Fingerprint)
	switch {
	case isUnique(err):
		return fmt.Errorf("invite: %w", api.ErrExists)
	case isCheck(err):
		return fmt.Errorf("an invite's kind is person or host: %w", api.ErrInvalid)
	}
	return err
}

func (x meshStore) Invite(ctx context.Context, id [16]byte) (api.MeshInvite, error) {
	i, err := scanInvite(dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT "+inviteCols+" FROM rookery.mesh_invites WHERE id = $1", id))
	return i, notFound(err, "invite")
}

func (x meshStore) InviteByToken(ctx context.Context, h []byte) (api.MeshInvite, error) {
	i, err := scanInvite(dbtx.On(ctx, x.s.pool).QueryRow(ctx, "SELECT "+inviteCols+" FROM rookery.mesh_invites WHERE token_hash = $1", h))
	return i, notFound(err, "invite")
}

func (x meshStore) UseInvite(ctx context.Context, id [16]byte, now time.Time) (api.MeshInvite, error) {
	i, err := scanInvite(dbtx.On(ctx, x.s.pool).QueryRow(ctx, `UPDATE rookery.mesh_invites SET uses = uses - 1
		WHERE id = $1 AND uses > 0 AND expires_at > $2 RETURNING `+inviteCols, id, now))
	return i, notFound(err, "invite")
}

func (x meshStore) Invites(ctx context.Context, now time.Time) ([]api.MeshInvite, error) {
	rows, err := dbtx.On(ctx, x.s.pool).Query(ctx, "SELECT "+inviteCols+" FROM rookery.mesh_invites WHERE uses > 0 AND expires_at > $1 ORDER BY created_at DESC", now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.MeshInvite, error) { return scanInvite(r) })
}

func (x meshStore) RemoveInvite(ctx context.Context, id [16]byte) error {
	t, err := dbtx.On(ctx, x.s.pool).Exec(ctx, "DELETE FROM rookery.mesh_invites WHERE id = $1", id)
	if err == nil && t.RowsAffected() == 0 {
		return fmt.Errorf("invite: %w", api.ErrNotFound)
	}
	return err
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/dyn"
	"github.com/aiviarium/magpie/internal/signal"
	"github.com/aiviarium/magpie/jobs"
)

// ---- access

type access struct{ s *Store }

func checkPrincipal(p string) error {
	if _, _, guest := api.GuestOf(p); p == "*" || guest {
		return nil
	}
	kind, id, ok := strings.Cut(p, ":")
	if !ok || id == "" || kind != "user" && kind != "group" && kind != "node" {
		return fmt.Errorf("%q is not a principal such as user:<sub>, group:<name>, node:<id>, peer:<hub>/user:<sub> or *: %w", p, api.ErrInvalid)
	}
	return nil
}

func scanGrant(row scanner) (api.ResourceGrant, error) {
	var g api.ResourceGrant
	var level, atn int64
	err := row.Scan(&g.Resource, &g.Principal, &level, &g.CreatedBy, &atn)
	g.Level, g.CreatedAt = api.Level(level), at(atn)
	return g, err
}

func (x access) Grant(ctx context.Context, g api.ResourceGrant) (api.ResourceGrant, error) {
	if err := jobs.CheckResource(g.Resource); err != nil {
		return g, err
	}
	if err := checkPrincipal(g.Principal); err != nil {
		return g, err
	}
	if g.Level < api.LevelView || g.Level > api.LevelManage {
		return g, fmt.Errorf("a level is view, use or manage: %w", api.ErrInvalid)
	}
	nowm := now()
	return scanGrant(x.s.w.QueryRowContext(ctx, `INSERT INTO grants (resource, principal, level, created_by, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (resource, principal) DO UPDATE SET level = EXCLUDED.level, created_by = EXCLUDED.created_by, created_at = EXCLUDED.created_at
		RETURNING resource, principal, level, created_by, created_at`, g.Resource, g.Principal, int64(g.Level), g.CreatedBy, nowm))
}

func (x access) Revoke(ctx context.Context, resource, principal string) error {
	t, err := x.s.w.ExecContext(ctx, "DELETE FROM grants WHERE resource = ? AND principal = ?", resource, principal)
	if err != nil {
		return err
	}
	if n, _ := t.RowsAffected(); n == 0 {
		return fmt.Errorf("no grant of %s on %s: %w", principal, resource, api.ErrNotFound)
	}
	return nil
}

const ancestors = `WITH RECURSIVE up(resource, depth) AS (
		SELECT ?, 0
		UNION ALL
		SELECT p.parent, up.depth + 1 FROM parents p JOIN up ON p.resource = up.resource WHERE up.depth < 16)`

func (x access) Grants(ctx context.Context, resource string) (api.ResourceGrants, error) {
	out := api.ResourceGrants{Grants: []api.ResourceGrant{}, Inherited: []api.ResourceGrant{}}
	var owner sql.NullString
	if err := x.s.w.QueryRowContext(ctx, "SELECT principal FROM owners WHERE resource = ?", resource).Scan(&owner); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if owner.Valid {
		out.Owner = owner.String
	}
	rows, err := x.s.w.QueryContext(ctx, ancestors+`
		SELECT g.resource, g.principal, g.level, g.created_by, g.created_at FROM grants g JOIN up ON g.resource = up.resource
		ORDER BY up.depth, g.level DESC, g.principal`, resource)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		g, err := scanGrant(rows)
		if err != nil {
			return out, err
		}
		if g.Resource == resource {
			out.Grants = append(out.Grants, g)
		} else {
			out.Inherited = append(out.Inherited, g)
		}
	}
	return out, rows.Err()
}

func (x access) principals(ctx context.Context, principal string) (ps []string, all bool, err error) {
	if principal == api.System.Principal {
		return nil, true, nil
	}
	ps, err = users(x).PrincipalsOf(ctx, principal)
	if err != nil {
		return nil, false, err
	}
	for _, p := range ps {
		if p == "group:"+api.AdminsGroup {
			return ps, true, nil
		}
	}
	return ps, false, nil
}

func (x access) Level(ctx context.Context, principal, resource string) (api.Level, error) {
	ps, all, err := x.principals(ctx, principal)
	if err != nil || all {
		return api.LevelManage, err
	}
	var l sql.NullInt64
	args := []any{resource}
	ownerSQL := "0"
	if len(ps) > 0 {
		ownerSQL = "CASE WHEN EXISTS (SELECT 1 FROM owners o JOIN up ON o.resource = up.resource WHERE o.principal IN (" + inClause(len(ps)) + ")) THEN 3 ELSE 0 END"
		for _, p := range ps {
			args = append(args, p)
		}
	}
	levelSQL := "SELECT " + ownerSQL + `, (SELECT max(g.level) FROM grants g JOIN up ON g.resource = up.resource WHERE g.principal IN (` + inClause(len(ps)) + `))`
	for _, p := range ps {
		args = append(args, p)
	}
	var n sql.NullInt64
	if err := x.s.w.QueryRowContext(ctx, ancestors+levelSQL, args...).Scan(&l, &n); err != nil {
		return api.LevelNone, err
	}
	if l.Valid && l.Int64 == 3 {
		return api.LevelManage, nil
	}
	if n.Valid {
		return api.Level(n.Int64), nil
	}
	return api.LevelNone, nil
}

func (x access) Filter(ctx context.Context, principal string, resources []string, level api.Level) ([]string, error) {
	if len(resources) > 1000 {
		return nil, fmt.Errorf("filter at most 1000 resources: %w", api.ErrInvalid)
	}
	out := []string{}
	for _, r := range resources {
		l, err := x.Level(ctx, principal, r)
		if err != nil {
			return nil, err
		}
		if l >= level {
			out = append(out, r)
		}
	}
	return out, nil
}

func (x access) SetOwner(ctx context.Context, resource, principal string) error {
	if err := jobs.CheckResource(resource); err != nil {
		return err
	}
	if principal == "" {
		_, err := x.s.w.ExecContext(ctx, "DELETE FROM owners WHERE resource = ?", resource)
		return err
	}
	_, err := x.s.w.ExecContext(ctx, `INSERT INTO owners (resource, principal) VALUES (?, ?)
		ON CONFLICT (resource) DO UPDATE SET principal = EXCLUDED.principal`, resource, principal)
	return err
}

func (x access) SetParent(ctx context.Context, resource, parent string) error {
	if err := jobs.CheckResource(resource); err != nil {
		return err
	}
	if parent == "" {
		_, err := x.s.w.ExecContext(ctx, "DELETE FROM parents WHERE resource = ?", resource)
		return err
	}
	if err := jobs.CheckResource(parent); err != nil {
		return err
	}
	tx, err := x.s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var cycle bool
	if err := tx.QueryRowContext(ctx, ancestors+` SELECT EXISTS (SELECT 1 FROM up WHERE resource = ?)`, parent, resource).Scan(&cycle); err != nil {
		return err
	}
	if cycle {
		return fmt.Errorf("%s is inside %s already: %w", parent, resource, api.ErrInvalid)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO parents (resource, parent) VALUES (?, ?)
		ON CONFLICT (resource) DO UPDATE SET parent = EXCLUDED.parent`, resource, parent); err != nil {
		return err
	}
	return tx.Commit()
}

func (x access) Forget(ctx context.Context, resource string) error {
	for _, q := range []string{"DELETE FROM grants WHERE resource = ?", "DELETE FROM owners WHERE resource = ?", "DELETE FROM parents WHERE resource = ?"} {
		if _, err := x.s.w.ExecContext(ctx, q, resource); err != nil {
			return err
		}
	}
	return nil
}

// ---- audit

type audit struct{ s *Store }

const auditCols = "seq, at, actor, coalesce(via, ''), action, coalesce(subject, ''), details, outcome"

func scanAudit(row scanner) (api.AuditEntry, error) {
	var e api.AuditEntry
	var seq, atn int64
	var details string
	var outcome sql.NullString
	if err := row.Scan(&seq, &atn, &e.Actor, &e.Via, &e.Action, &e.Subject, &details, &outcome); err != nil {
		return e, err
	}
	e.Seq, e.At = uint64(seq), at(atn)
	if outcome.Valid {
		e.Outcome = parseFailure([]byte(outcome.String))
	}
	var err error
	if e.Details, err = dyn.UnmarshalValues([]byte(details)); e.Details == nil {
		e.Details = api.Values{}
	}
	return e, err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (x audit) Record(ctx context.Context, e api.AuditEntry) (uint64, error) {
	if e.Actor == "" || e.Action == "" {
		return 0, fmt.Errorf("an entry has an actor and an action: %w", api.ErrInvalid)
	}
	details, err := dyn.MarshalValues(e.Details)
	if err != nil {
		return 0, err
	}
	var seq int64
	err = x.s.w.QueryRowContext(ctx, `INSERT INTO audit (at, actor, via, action, subject, details, outcome)
		VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING seq`,
		now(), e.Actor, nullIfEmpty(e.Via), e.Action, nullIfEmpty(e.Subject), string(details), jsonValue(failureBytes(e.Outcome))).Scan(&seq)
	if err == nil {
		x.s.sig.Notify(signal.Audit)
	}
	return uint64(seq), err
}

// actionFilter matches an action against names and prefixes ending in *.
func actionFilter(actions []string, args *[]any) string {
	if len(actions) == 0 {
		return "1 = 1"
	}
	var conds []string
	for _, a := range actions {
		if p, ok := strings.CutSuffix(a, "*"); ok {
			conds = append(conds, "substr(action, 1, length(?)) = ?")
			*args = append(*args, p, p)
		} else {
			conds = append(conds, "action = ?")
			*args = append(*args, a)
		}
	}
	return "(" + strings.Join(conds, " OR ") + ")"
}

func (x audit) List(ctx context.Context, q api.AuditQuery) (api.AuditPage, error) {
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var args []any
	where := []string{actionFilter(q.Actions, &args)}
	if q.After != "" {
		n, err := strconv.ParseUint(q.After, 10, 63)
		if err != nil {
			return api.AuditPage{}, fmt.Errorf("a bad cursor: %w", api.ErrInvalid)
		}
		where = append(where, "seq < ?")
		args = append(args, int64(n))
	}
	if q.Actor != "" {
		where = append(where, "actor = ?")
		args = append(args, q.Actor)
	}
	if q.Subject != "" {
		where = append(where, "subject = ?")
		args = append(args, q.Subject)
	}
	if !q.Since.IsZero() {
		where = append(where, "at >= ?")
		args = append(args, micros(q.Since))
	}
	if !q.Until.IsZero() {
		where = append(where, "at < ?")
		args = append(args, micros(q.Until))
	}
	if q.FailedOnly {
		where = append(where, "outcome IS NOT NULL")
	}
	args = append(args, limit+1)
	rows, err := x.s.w.QueryContext(ctx, "SELECT "+auditCols+" FROM audit WHERE "+strings.Join(where, " AND ")+
		" ORDER BY seq DESC LIMIT ?", args...)
	if err != nil {
		return api.AuditPage{}, err
	}
	defer rows.Close()
	page := api.AuditPage{Entries: []api.AuditEntry{}}
	for rows.Next() {
		e, err := scanAudit(rows)
		if err != nil {
			return api.AuditPage{}, err
		}
		page.Entries = append(page.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return api.AuditPage{}, err
	}
	if len(page.Entries) > limit {
		page.Next = strconv.FormatUint(page.Entries[limit-1].Seq, 10)
		page.Entries = page.Entries[:limit]
	}
	return page, nil
}

func (x audit) Since(ctx context.Context, after uint64, actions []string, limit int) ([]api.AuditEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	args := []any{int64(after)}
	where := actionFilter(actions, &args)
	args = append(args, limit)
	rows, err := x.s.w.QueryContext(ctx, "SELECT "+auditCols+" FROM audit WHERE seq > ? AND "+where+" ORDER BY seq LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.AuditEntry{}
	for rows.Next() {
		e, err := scanAudit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (x audit) Head(ctx context.Context) (uint64, error) {
	var h int64
	err := x.s.w.QueryRowContext(ctx, "SELECT coalesce(max(seq), 0) FROM audit").Scan(&h)
	return uint64(h), err
}

func (x audit) Changed(ctx context.Context) <-chan struct{} {
	return x.s.sig.Subscribe(ctx, signal.Audit)
}

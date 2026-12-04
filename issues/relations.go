package issues

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
)

// Relation kinds, seen from the issue that has the relation.
const (
	Blocks       = "blocks"
	BlockedBy    = "blockedBy"
	Related      = "related"
	Duplicates   = "duplicates"
	DuplicatedBy = "duplicatedBy"
)

// RelationKinds are the kinds, as the interface names them.
var RelationKinds = []string{Blocks, BlockedBy, Related, Duplicates, DuplicatedBy}

// Relation is a relation to another issue.
type Relation struct {
	Kind  string
	Issue [16]byte
	Key   string
	// Space is the other issue's, which may be one the caller of a
	// facet does not see.
	Space [16]byte
}

// stored turns a relation seen from a into the row that keeps it.
func stored(a, b [16]byte, kind string) (from, to [16]byte, k string, err error) {
	switch kind {
	case Blocks, Duplicates:
		return a, b, kind, nil
	case BlockedBy:
		return b, a, Blocks, nil
	case DuplicatedBy:
		return b, a, Duplicates, nil
	case Related:
		if string(b[:]) < string(a[:]) {
			a, b = b, a
		}
		return a, b, Related, nil
	}
	return a, b, "", fmt.Errorf("no such relation %q: %w", kind, api.ErrInvalid)
}

func (s *Issues) fillRelations(ctx context.Context, list []Issue, at map[[16]byte]int, idList [][16]byte) error {
	rows, err := s.q(ctx).Query(ctx, `SELECT r.issue, r.other, r.kind, coalesce(sa.key, ''), a.number, a.space_id, coalesce(sb.key, ''), b.number, b.space_id
		FROM rookery.issue_relations r
		JOIN rookery.issues a ON a.id = r.issue JOIN rookery.spaces sa ON sa.id = a.space_id
		JOIN rookery.issues b ON b.id = r.other JOIN rookery.spaces sb ON sb.id = b.space_id
		WHERE r.issue = ANY($1) OR r.other = ANY($1) ORDER BY r.created_at, r.issue, r.other`, idList)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var from, to, fromSpace, toSpace [16]byte
		var kind, fromKey, toKey string
		var fromN, toN int64
		if err := rows.Scan(&from, &to, &kind, &fromKey, &fromN, &fromSpace, &toKey, &toN, &toSpace); err != nil {
			return err
		}
		if n, ok := at[from]; ok {
			list[n].Relations = append(list[n].Relations, Relation{Kind: kind, Issue: to, Key: Issue{SpaceKey: toKey, Number: toN}.Key(), Space: toSpace})
		}
		if n, ok := at[to]; ok {
			back := map[string]string{Blocks: BlockedBy, Duplicates: DuplicatedBy, Related: Related}[kind]
			list[n].Relations = append(list[n].Relations, Relation{Kind: back, Issue: from, Key: Issue{SpaceKey: fromKey, Number: fromN}.Key(), Space: fromSpace})
		}
	}
	return rows.Err()
}

// opposite is a relation seen from its other end.
func opposite(kind string) string {
	switch kind {
	case Blocks:
		return BlockedBy
	case BlockedBy:
		return Blocks
	case Duplicates:
		return DuplicatedBy
	case DuplicatedBy:
		return Duplicates
	}
	return kind
}

// lockPair locks two issues in the order of their ids, so two calls on
// the same pair don't wait on each other.
func (s *Issues) lockPair(ctx context.Context, tx pgx.Tx, a, b [16]byte) (Issue, Issue, error) {
	first, second := a, b
	if string(b[:]) < string(a[:]) {
		first, second = b, a
	}
	i1, err := s.lock(ctx, tx, first)
	if err != nil {
		return Issue{}, Issue{}, err
	}
	i2, err := s.lock(ctx, tx, second)
	if err != nil {
		return Issue{}, Issue{}, err
	}
	if first == a {
		return i1, i2, nil
	}
	return i2, i1, nil
}

// Relate adds a relation between two issues, recorded on both.
func (s *Issues) Relate(ctx context.Context, a, b [16]byte, kind, by string) (Issue, error) {
	if a == b {
		return Issue{}, fmt.Errorf("an issue does not relate to itself: %w", api.ErrInvalid)
	}
	from, to, k, err := stored(a, b, kind)
	if err != nil {
		return Issue{}, err
	}
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		ia, ib, err := s.lockPair(ctx, tx, a, b)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO rookery.issue_relations (issue, other, kind, created_by) VALUES ($1, $2, $3, $4)
			ON CONFLICT DO NOTHING`, from, to, k, by)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err := s.record(ctx, tx, a, ia.Space, by, "relation", nil, api.Values{"kind": kind, "issue": ids.Hex(b)}); err != nil {
			return err
		}
		return s.record(ctx, tx, b, ib.Space, by, "relation", nil, api.Values{"kind": opposite(kind), "issue": ids.Hex(a)})
	})
	if err != nil {
		return Issue{}, err
	}
	return s.Get(ctx, a)
}

// Unrelate takes a relation away.
func (s *Issues) Unrelate(ctx context.Context, a, b [16]byte, kind, by string) (Issue, error) {
	from, to, k, err := stored(a, b, kind)
	if err != nil {
		return Issue{}, err
	}
	err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		ia, ib, err := s.lockPair(ctx, tx, a, b)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "DELETE FROM rookery.issue_relations WHERE issue = $1 AND other = $2 AND kind = $3", from, to, k)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err := s.record(ctx, tx, a, ia.Space, by, "relation", api.Values{"kind": kind, "issue": ids.Hex(b)}, nil); err != nil {
			return err
		}
		return s.record(ctx, tx, b, ib.Space, by, "relation", api.Values{"kind": opposite(kind), "issue": ids.Hex(a)}, nil)
	})
	if err != nil {
		return Issue{}, err
	}
	return s.Get(ctx, a)
}

// Subscribe tells a person of an issue's changes from now on, or stops
// (on false).
func (s *Issues) Subscribe(ctx context.Context, id [16]byte, principal string, on bool) (Issue, error) {
	i, err := s.Get(ctx, id)
	if err != nil {
		return i, err
	}
	if on == slices.Contains(i.Subscribers, principal) {
		return i, nil
	}
	if on {
		err = dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
			return subscribe(ctx, tx, id, []string{principal})
		})
	} else {
		_, err = s.q(ctx).Exec(ctx, "DELETE FROM rookery.issue_subscribers WHERE issue = $1 AND principal = $2", id, principal)
	}
	if err != nil {
		return i, err
	}
	return s.Get(ctx, id)
}

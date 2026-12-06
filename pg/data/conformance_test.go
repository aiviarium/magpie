package data_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/data/datatest"
	pgdata "github.com/aiviarium/magpie/pg/data"
	"github.com/aiviarium/magpie/pg/pgtest"
)

func TestConformance(t *testing.T) {
	datatest.Run(t, func(t *testing.T) func() datatest.Backend {
		url, key := pgtest.URL(t), pgtest.Key(t)
		return func() datatest.Backend {
			st := pgtest.StoreKey(t, url, key)
			d, err := pgdata.New(pgdata.Options{Pool: st.Pool(), Platform: st, Signals: st, Poll: 100 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			return datatest.Backend{Storage: d, Platform: st, Signals: st,
				TrimFeed: func(ctx context.Context, through uint64) error {
					_, err := st.Pool().Exec(ctx, "UPDATE magpie.change_counter SET trimmed_through = $1", through)
					return err
				},
				Seed: seed(st.Pool())}
		}
	})
}

// seed inserts recorded rows as the Rust store kept them, so the filter's
// recordings replay through Postgres's own SQL (storage.conformance.recorded_filter_cases).
func seed(pool *pgxpool.Pool) func(ctx context.Context, ns string, def data.CollectionDef, rows []datatest.SeedRow) error {
	return func(ctx context.Context, ns string, def data.CollectionDef, rows []datatest.SeedRow) error {
		table := `"` + data.Schema(ns) + `"."` + def.Name + `"`
		for _, row := range rows {
			cols := []string{"id", "space_id", "user_id", "created_at", "created_by"}
			vals := []string{"$1", "$2::uuid", "$3::uuid", "coalesce($4, now())", "$5"}
			args := []any{row.ID, optional(row.Space), optional(row.User), row.CreatedAt, row.CreatedBy}
			arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
			if def.IsLog() {
				cols = append(cols, "seq")
				vals = append(vals, arg(row.Seq))
			} else {
				rev := row.Rev
				if rev == 0 {
					rev = 1
				}
				cols = append(cols, "rev", "updated_at", "deleted_at")
				vals = append(vals, arg(rev), "coalesce("+arg(row.UpdatedAt)+", now())", arg(row.DeletedAt))
			}
			for i := range def.Fields {
				f := &def.Fields[i]
				cols = append(cols, `"`+f.Name+`"`)
				vals = append(vals, arg(row.Values[f.Name])+"::"+f.SQLType())
			}
			sql := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table, strings.Join(cols, ", "), strings.Join(vals, ", "))
			if _, err := pool.Exec(ctx, sql, args...); err != nil {
				return err
			}
		}
		return nil
	}
}

func optional(id [16]byte) any {
	if id == ([16]byte{}) {
		return nil
	}
	return id
}

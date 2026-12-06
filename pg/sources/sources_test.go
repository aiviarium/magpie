package sources_test

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/aiviarium/magpie/internal/ids"
	"github.com/aiviarium/magpie/pg/pgtest"
	pgsources "github.com/aiviarium/magpie/pg/sources"
	"github.com/aiviarium/magpie/sources"
	"github.com/aiviarium/magpie/sources/sourcestest"
)

func TestConformance(t *testing.T) {
	sourcestest.Run(t, func(t *testing.T) func() sourcestest.Backend {
		url, key := pgtest.URL(t), pgtest.Key(t)
		return func() sourcestest.Backend {
			st := pgtest.StoreKey(t, url, key)
			s, err := pgsources.New(pgsources.Options{Pool: st.Pool(), Platform: st, Signals: st})
			if err != nil {
				t.Fatal(err)
			}
			return sourcestest.Backend{Storage: s, Platform: st,
				NewSpace: func(ctx context.Context, owner string) ([16]byte, error) {
					id := ids.New()
					slug := "s-" + hex.EncodeToString(id[:4])
					_, err := st.Pool().Exec(ctx, `INSERT INTO magpie.spaces (id, slug, name, kind, owner) VALUES ($1, $2, $2, 'board', $3)`, id, slug, owner)
					if err != nil {
						return id, err
					}
					return id, st.Access().SetOwner(ctx, "space://"+hex.EncodeToString(id[:]), owner)
				}}
		}
	})
}

var _ sources.Storage = (*pgsources.Sources)(nil)

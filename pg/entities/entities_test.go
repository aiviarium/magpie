package entities_test

import (
	"testing"

	"github.com/aiviarium/magpie/entities/entitiestest"
	pgentities "github.com/aiviarium/magpie/pg/entities"
	"github.com/aiviarium/magpie/pg/pgtest"
)

func TestConformance(t *testing.T) {
	entitiestest.Run(t, func(t *testing.T) func() entitiestest.Backend {
		url := pgtest.URL(t)
		return func() entitiestest.Backend {
			return entitiestest.Backend{Storage: pgentities.Storage{Pool: pgtest.Pool(t, url)}}
		}
	})
}

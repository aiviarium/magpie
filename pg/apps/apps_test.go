package apps_test

import (
	"testing"

	"github.com/aiviarium/magpie/apps"
	"github.com/aiviarium/magpie/apps/appstest"
	pgapps "github.com/aiviarium/magpie/pg/apps"
	"github.com/aiviarium/magpie/pg/pgtest"
)

func TestConformance(t *testing.T) {
	appstest.Run(t, func(t *testing.T) func() apps.Storage {
		url := pgtest.URL(t)
		return func() apps.Storage { return pgapps.Storage{Pool: pgtest.Pool(t, url)} }
	})
}

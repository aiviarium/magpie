package signin_test

import (
	"testing"

	"github.com/aiviarium/magpie/pg/pgtest"
	pgsignin "github.com/aiviarium/magpie/pg/signin"
	"github.com/aiviarium/magpie/signin"
	"github.com/aiviarium/magpie/signin/signintest"
)

func TestConformance(t *testing.T) {
	signintest.Run(t, func(t *testing.T) func() signin.Storage {
		url := pgtest.URL(t)
		return func() signin.Storage { return pgsignin.Storage{Pool: pgtest.Pool(t, url)} }
	})
}

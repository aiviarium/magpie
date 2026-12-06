package blobs_test

import (
	"testing"

	"github.com/aiviarium/magpie/blobs"
	"github.com/aiviarium/magpie/blobs/blobstest"
	pgblobs "github.com/aiviarium/magpie/pg/blobs"
	"github.com/aiviarium/magpie/pg/pgtest"
)

func TestConformance(t *testing.T) {
	blobstest.Run(t, func(t *testing.T) func() blobs.Storage {
		url := pgtest.URL(t)
		return func() blobs.Storage { return pgblobs.Storage{Pool: pgtest.Pool(t, url)} }
	})
}

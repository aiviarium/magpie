package apitest_test

import (
	"testing"
	"time"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/apitest"
	"github.com/aiviarium/rookery/platform/jobs"
)

func TestFakeFacilities(t *testing.T) {
	apitest.RunFacilities(t, func(t *testing.T) func() api.Facilities {
		b := apitest.NewFake()
		b.JobOptions = jobs.Options{Lease: 300 * time.Millisecond, Backoff: 20 * time.Millisecond}
		return func() api.Facilities { return b.Open() }
	})
}

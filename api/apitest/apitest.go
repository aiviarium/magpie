// Package apitest checks that an implementation of api.Facilities behaves as
// the domain expects. The store on Postgres and the in-memory fake both run
// it, so the fake the tests use cannot drift from the real thing.
package apitest

import (
	"context"
	"testing"
	"time"
)

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

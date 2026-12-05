package main

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aiviarium/magpie/pg/pgtest"
)

// The dev host starts on a fresh database, prints the line a client's
// tests read, serves its page, and stops with its context.
func TestRun(t *testing.T) {
	pgtest.URL(t) // skips without Postgres
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	rctx, stop := context.WithCancel(ctx)
	infos, done := make(chan Info, 1), make(chan error, 1)
	go func() {
		done <- run(rctx, options{listen: "127.0.0.1:0", postgres: os.Getenv(pgtest.Env), ready: func(i Info) { infos <- i }})
	}()
	select {
	case info := <-infos:
		if info.Owner == "" || info.Member == "" || info.Owner == info.Member || info.Config["activeProfileId"] != "devhub" {
			t.Fatalf("the line: %+v", info)
		}
		res, err := http.Get(info.URL + "sparrow/connect")
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	case err := <-done:
		t.Fatalf("the dev host ended: %v", err)
	case <-ctx.Done():
		t.Fatal("the dev host did not become ready")
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRunNeedsPostgres(t *testing.T) {
	if err := run(context.Background(), options{listen: "127.0.0.1:0"}); err == nil {
		t.Fatal("started without Postgres")
	}
}

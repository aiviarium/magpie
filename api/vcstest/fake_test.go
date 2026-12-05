package vcstest_test

import (
	"context"
	"testing"
	"time"

	"github.com/aiviarium/magpie/api/vcstest"
	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/interfaces/conform"
)

func TestFakeKeepsTheContract(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fake := vcstest.NewFake()
	fake.Create("depot/game", "Game")
	f, err := fake.Facet("depot.vcs")
	if err != nil {
		t.Fatal(err)
	}
	conform.AssertImplements(t, f, interfaces.Vcs)
	call := vcstest.Serve(t, ctx, "depot", f, "user:ada")
	vcstest.Contract(t, vcstest.Harness{Ctx: ctx, Call: call, Repo: "depot/game",
		Write: func(path string, data []byte) { fake.Write("depot/game", path, data) }})
}

package vcstest_test

import (
	"context"
	"testing"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/wire"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/platform/api/vcstest"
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
	srv := node.New(node.Options{ID: "depot"})
	if _, err := srv.Add(ctx, f); err != nil {
		t.Fatal(err)
	}
	c, s := mem.Pipe(mem.Options{})
	go func() { _ = srv.Serve(ctx, s, nil) }()
	client := node.New(node.Options{})
	if err := client.Connect(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	call := func(method string, in any) (any, error) {
		o := &session.CallOptions{Metadata: wire.Metadata{}}
		o.Metadata.SetPrincipal("user:ada")
		cc, err := client.Open(ctx, "depot.vcs", method, in, o)
		if err != nil {
			return nil, err
		}
		return cc.Response(ctx)
	}
	vcstest.Contract(t, vcstest.Harness{Ctx: ctx, Call: call, Repo: "depot/game",
		Write: func(path string, data []byte) { fake.Write("depot/game", path, data) }})
}

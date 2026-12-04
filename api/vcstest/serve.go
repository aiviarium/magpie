package vcstest

import (
	"context"
	"testing"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/session"
	"github.com/aiviarium/sparrow/go/transport/mem"
	"github.com/aiviarium/sparrow/go/wire"
)

// Serve serves a provider's facet on a node of its own, nodeID, over an
// in-memory link, and answers a Call that calls it as principal.
func Serve(t testing.TB, ctx context.Context, nodeID string, f *node.Facet, principal string) func(method string, in any) (any, error) {
	t.Helper()
	srv := node.New(node.Options{ID: nodeID})
	if _, err := srv.Add(ctx, f); err != nil {
		t.Fatal(err)
	}
	c, s := mem.Pipe(mem.Options{})
	go func() { _ = srv.Serve(ctx, s, nil) }()
	client := node.New(node.Options{})
	if err := client.Connect(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	name := f.Def.Name
	return func(method string, in any) (any, error) {
		o := &session.CallOptions{Metadata: wire.Metadata{}}
		o.Metadata.SetPrincipal(principal)
		cc, err := client.Open(ctx, name, method, in, o)
		if err != nil {
			return nil, err
		}
		return cc.Response(ctx)
	}
}

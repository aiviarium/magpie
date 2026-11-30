package plugins

import (
	"context"
	"testing"

	"github.com/aiviarium/sparrow/go/wire"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/apitest"
	"github.com/aiviarium/rookery/platform/exthost"
)

// A call's space reaches the plugin only when its caller may view it.
func TestSpaceOf(t *testing.T) {
	ctx := context.Background()
	p := apitest.NewFake().Open()
	const space = "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"
	if _, err := p.Access().Grant(ctx, api.ResourceGrant{Resource: "space://0190a1b2c3d47e5f8a9b0c1d2e3f4a5b", Principal: "user:ada", Level: api.LevelView}); err != nil {
		t.Fatal(err)
	}
	md := func(v string) wire.Metadata {
		m := wire.Metadata{}
		if v != "" {
			exthost.SetText(m, exthost.SpaceKey, v)
		}
		return m
	}
	ada, bob := api.Actor{Principal: "user:ada"}, api.Actor{Principal: "user:bob"}
	for _, c := range []struct {
		name, in string
		who      api.Actor
		want     string
	}{
		{"dashed, for someone who may view it", space, ada, space},
		{"bare hex", "0190a1b2c3d47e5f8a9b0c1d2e3f4a5b", ada, space},
		{"for someone who may not", space, bob, ""},
		{"the local socket", space, api.Actor{Principal: "local", Local: true}, space},
		{"none", "", ada, ""},
		{"not a UUID", "space://x", ada, ""},
	} {
		if got := spaceOf(ctx, p, md(c.in), c.who); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

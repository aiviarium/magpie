package plugins_test

import (
	"context"
	"testing"

	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/rookery/platform/plugins"
)

func TestManagerInstallRefusesIncompatibleRookery(t *testing.T) {
	ctx := context.Background()
	st := plugins.NewMemoryStore()
	m := plugins.New(plugins.Options{Store: st})
	raw := []byte(`{"id":"future","name":"Future","version":"1.0.0","requires":{"rookery":">=2.0.0","capabilities":["plugin-v2"]},"entry":{"definition":"plugin.ts"}}`)
	man, err := plugindef.ParseManifestSyntax(raw)
	if err != nil {
		t.Fatal(err)
	}
	def := &plugindef.Definition{}
	if _, err := def.Encode(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(ctx, plugins.Install{Manifest: man, Definition: def}); err == nil {
		t.Fatal("expected Manager.Install to refuse incompatible manifest")
	}
	if recs, err := st.List(ctx); err != nil || len(recs) != 0 {
		t.Fatalf("refused install wrote record: %+v %v", recs, err)
	}
}

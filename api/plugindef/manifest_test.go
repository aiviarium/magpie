package plugindef_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/plugindef"
)

func TestManifest(t *testing.T) {
	m, err := plugindef.ReadManifest("../../plugins/testdata/fixture")
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "fixture" || m.Entry.Server != "host.ts" || m.Entry.Definition != "plugin.ts" || !m.Allows("jobs") {
		t.Fatalf("%+v", m)
	}
	const entry = `"entry":{"definition":"plugin.ts"}`
	for _, bad := range []string{
		`{"id":"Bad","name":"x","version":"1.0.0",` + entry + `}`,
		`{"id":"rookery","name":"x","version":"1.0.0",` + entry + `}`,
		`{"id":"x","name":"x","version":"one",` + entry + `}`,
		`{"id":"x","name":"x","version":"1.0.0"}`,
		`{"id":"x","name":"x","version":"1.0.0","entry":{"definition":"plugin.ts","server":"../evil.ts"}}`,
		`{"id":"x","name":"x","version":"1.0.0",` + entry + `,"contributes":{}}`,
		`{"id":"x","name":"x","version":"1.0.0",` + entry + `,"permissions":["root"]}`,
		`{"id":"x","name":"x","version":"1.0.0",` + entry + `,"requires":{"rookery":"soon"}}`,
		`{"id":"x","name":"x","version":"1.0.0",` + entry + `,"requires":{"capabilities":["Bad Cap"]}}`,
		`{"id":"x","name":"x","version":"1.0.0",` + entry + `,"requires":{"capabilities":["plugin-sources","plugin-sources"]}}`,
		`{"id":"x","name":"x","version":"1.0.0",` + entry + `,"requires":{"plugins":{"Y":"^1.0.0"}}}`,
	} {
		if _, err := plugindef.ParseManifest([]byte(bad)); !errors.Is(err, api.ErrInvalid) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	for _, unmet := range []string{
		`{"id":"x","name":"x","version":"1.0.0",` + entry + `,"requires":{"rookery":">=2.0.0"}}`,
		`{"id":"x","name":"x","version":"1.0.0",` + entry + `,"requires":{"capabilities":["plugin-v2"]}}`,
	} {
		if _, err := plugindef.ParseManifestSyntax([]byte(unmet)); err != nil {
			t.Errorf("ParseManifestSyntax(%s): %v", unmet, err)
		}
		if _, err := plugindef.ParseManifest([]byte(unmet)); !errors.Is(err, api.ErrPrecondition) || !errors.Is(err, plugindef.ErrIncompatibleRookery) {
			t.Errorf("ParseManifest(%s): %v", unmet, err)
		}
	}
	if m, err := plugindef.ParseManifest([]byte(`{"id":"x","name":"x","version":"1.0.0",` + entry + `,"requires":{"rookery":">=1.1.0","capabilities":["plugin-sources","plugin-releases"]}}`)); err != nil || len(m.Requires.Capabilities) != 2 {
		t.Errorf("supported requires: m=%+v err=%v", m, err)
	}
}

// Every plugin.json in the repository follows the published schema.
func TestRepositoryManifests(t *testing.T) {
	dirs, _ := filepath.Glob("../../../rookery/plugins/*/plugin.json")
	dirs = append(dirs, "../../plugins/testdata/fixture/plugin.json")
	if len(dirs) < 8 {
		t.Fatalf("found %v", dirs)
	}
	for _, p := range dirs {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := plugindef.ParseManifest(b); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

func TestInRange(t *testing.T) {
	for _, c := range []struct {
		v, r string
		ok   bool
	}{
		{"1.0.0", "^1.0.0", true}, {"1.4.2", "^1.0.0", true}, {"2.0.0", "^1.0.0", false},
		{"0.3.1", "^0.3.0", true}, {"0.4.0", "^0.3.0", false}, {"1.2.9", "~1.2.0", true}, {"1.3.0", "~1.2.0", false},
		{"1.0.0", ">=1.0.0 <2.0.0", true}, {"2.0.0", ">=1.0.0 <2.0.0", false}, {"1.0.0", "*", true}, {"1.0.0", "1.0.0", true},
	} {
		ok, err := plugindef.InRange(c.v, c.r)
		if err != nil || ok != c.ok {
			t.Errorf("%s in %s: %v %v", c.v, c.r, ok, err)
		}
	}
}

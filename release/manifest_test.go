package release

import (
	"encoding/json"
	"testing"

	"github.com/aiviarium/sparrow/go/compat"

	"github.com/aiviarium/magpie/interfaces"
)

func TestManifest(t *testing.T) {
	commit := "4f1c9ab04f1c9ab04f1c9ab04f1c9ab04f1c9ab0"
	b, err := json.Marshal(Manifest("v0.3.0", commit))
	if err != nil {
		t.Fatal(err)
	}
	// What the release publishes reads back as a valid manifest.
	got, err := compat.ParseManifest(b)
	if err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	if got.Component != "magpie" || got.Version != "0.3.0" || got.Commit != commit {
		t.Fatalf("identity: %+v", got)
	}
	for _, d := range interfaces.All() {
		if got.Provides[d.Name] != d.Version {
			t.Errorf("provides %s = %q, want %s", d.Name, got.Provides[d.Name], d.Version)
		}
	}
	if len(got.Provides) != len(interfaces.All())+2 || got.Provides["sparrow.protocol"] != "2.0.0" || got.Provides["sparrow.directory"] != "1.0.0" {
		t.Fatalf("provides: %v", got.Provides)
	}
	if len(got.Requires) != 2 || got.Requires["sparrow.protocol"] != "^2.0.0" || got.Requires["sparrow.hub.admin"] != "^1.3.0" {
		t.Fatalf("requires: %v", got.Requires)
	}
}

func TestManifestOfADevelopmentBuild(t *testing.T) {
	for in, want := range map[string]string{"dev": "0.0.0-dev", "": "0.0.0-dev", "0.0.0-dev+1a2b3c4": "0.0.0-dev+1a2b3c4", "0.8.0-rc.1": "0.8.0-rc.1"} {
		m := Manifest(in, "not a commit")
		if m.Version != want {
			t.Errorf("%q: version %q, want %q", in, m.Version, want)
		}
		if err := m.Validate(); err != nil {
			t.Errorf("%q: %v", in, err)
		}
	}
}

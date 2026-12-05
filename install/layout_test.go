package install

import (
	"testing"

	"github.com/aiviarium/magpie/upgrade"
)

// The upgrader finds what the install put in place.
func TestUpgradeLayout(t *testing.T) {
	if got, want := DefaultLayout().Upgrade(), upgrade.DefaultLayout(); got != want {
		t.Fatalf("the install lays out the upgrade as %+v; package upgrade expects %+v", got, want)
	}
}

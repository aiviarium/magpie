// Package deprule checks the dependency rule: Magpie depends on no other
// Aiviarium project but Sparrow, and names none of those built on Sparrow
// beside it or on top of it.
package deprule

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

// others are the module paths of the Aiviarium projects Magpie must not
// depend on.
var others = []string{"github.com/aiviarium/rookery", "github.com/aiviarium/crow", "github.com/aiviarium/parrot"}

// Magpie, its commands and its tests included, depends on no other project's
// module, directly or not.
func TestNoOtherProject(t *testing.T) {
	c := exec.Command("go", "list", "-test", "-deps", "-f", "{{.ImportPath}}", "./...")
	c.Dir = "../.."
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		t.Fatalf("go list: %v\n%s", err, errb.String())
	}
	n := 0
	for _, p := range strings.Fields(out.String()) {
		n++
		if m := other(p); m != "" {
			t.Errorf("Magpie depends on %s: it depends on no other project but Sparrow", p)
		}
	}
	if n < 50 {
		t.Fatalf("go list named only %d packages", n)
	}
}

// other is the module of others that p is in, or "".
func other(p string) string {
	for _, m := range others {
		if p == m || strings.HasPrefix(p, m+"/") {
			return m
		}
	}
	return ""
}

func TestOther(t *testing.T) {
	for p, want := range map[string]string{
		"github.com/aiviarium/rookery":            "github.com/aiviarium/rookery",
		"github.com/aiviarium/parrot/agent":       "github.com/aiviarium/parrot",
		"github.com/aiviarium/crowd":              "",
		"github.com/aiviarium/sparrow/go/session": "",
		"github.com/aiviarium/magpie/data":        "",
	} {
		if got := other(p); got != want {
			t.Errorf("other(%q) = %q, want %q", p, got, want)
		}
	}
}

package deprule

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

const module = "github.com/aiviarium/magpie/"

// waiting are the packages that reach Postgres themselves still, and why.
var waiting = map[string]string{
	"documents":  "mono#95 moves the apps onto the primitives",
	"issues":     "mono#95 moves the apps onto the primitives",
	"messages":   "mono#95 moves the apps onto the primitives",
	"data":       "mono#92's second step",
	"entities":   "mono#92's second step",
	"sources":    "mono#92's second step",
	"signin":     "mono#92's second step",
	"parts":      "mono#92's second step: it hands the pool to the parts above",
	"cmd/devhub": "mono#92's second step",
}

// database reports whether p is a package of Postgres's.
func database(p string) bool {
	return strings.HasPrefix(p, "github.com/jackc/pgx/") || p == module+"pg/dbtx"
}

// Only the backend, pg/, reaches Postgres: each part reaches its records
// through its own Storage interface.
func TestPgxOnlyInBackend(t *testing.T) {
	c := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}}`, "./...")
	c.Dir = "../.."
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		t.Fatalf("go list: %v\n%s", err, errb.String())
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		f := strings.Fields(line)
		p := strings.TrimPrefix(f[0], module)
		if p == "pg" || strings.HasPrefix(p, "pg/") {
			continue
		}
		for _, imp := range f[1:] {
			if !database(imp) {
				continue
			}
			if _, ok := waiting[p]; ok {
				seen[p] = true
				continue
			}
			t.Errorf("%s imports %s: declare what it needs in the part's Storage interface and implement it in pg/%s", p, imp, p)
		}
	}
	for p, why := range waiting {
		if !seen[p] {
			t.Errorf("%s no longer reaches Postgres (%s): take it off the waiting list", p, why)
		}
	}
}

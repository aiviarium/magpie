// Package plugins installs and runs plugins: it reads a plugin's
// manifest (plugin.json), evaluates its definition (plugin.ts) in the
// sandbox, keeps one record per installed plugin with the definition it
// was installed with, installs its collections, SQL and webhooks through
// the parts that own them, activates its server half in the extension
// host, publishes the facets that half builds on node rookery as
// rookery.p.<plugin>[.<name>], runs the job kinds it registers, and signs
// its client half as a web module the hub serves (Web Profile 9.4, 9.5).
package plugins

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/aiviarium/rookery/platform/api"
)

// Migration is one file of a plugin's migrations/ folder, NNNN.json.
type Migration struct {
	Version int64
	File    string
	Body    []byte
}

// ReadMigrations reads dir/migrations/*.json in version order.
func ReadMigrations(dir string) ([]Migration, error) {
	es, err := os.ReadDir(filepath.Join(dir, "migrations"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Migration
	for _, e := range es {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		v, err := strconv.ParseInt(strings.TrimSuffix(name, ".json"), 10, 64)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("migrations/%s: a migration is named by its number, such as 0002.json: %w", name, api.ErrInvalid)
		}
		b, err := os.ReadFile(filepath.Join(dir, "migrations", name))
		if err != nil {
			return nil, err
		}
		out = append(out, Migration{Version: v, File: name, Body: b})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

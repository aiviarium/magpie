// Package plugins installs and runs plugins: it reads a plugin's folder
// (plugin.json), installs its data, SQL, settings and connection types
// through the parts that own them, activates its host half in the
// extension host, publishes the host half's facets on node rookery as
// rookery.p.<plugin>, runs its jobs, and signs its client half as a web
// module the hub serves (Web Profile 9.4, 9.5).
package plugins

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/aiviarium/rookery/platform/api"
)

// Manifest is what this package reads of plugin.json. Raw is the whole
// file, which the parts read for what they own.
type Manifest struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	APIVersion  string `json:"apiVersion"`
	Description string `json:"description"`
	// Host and Client are the halves' entries, relative to the folder.
	Host   string `json:"host"`
	Client string `json:"client"`
	// Provides.Services are services the host half implements, each
	// published as rookery.p.<plugin>.<service>.
	Provides struct {
		Services []string `json:"services"`
	} `json:"provides"`
	Contributes struct {
		Jobs     []JobDecl     `json:"jobs"`
		Webhooks []WebhookDecl `json:"webhooks"`
	} `json:"contributes"`

	Raw []byte `json:"-"`
}

// JobDecl is a job of contributes.jobs. Its id is its kind.
type JobDecl struct {
	ID          string          `json:"id"`
	Title       string          `json:"title"`
	TimeoutSecs int             `json:"timeoutSecs"`
	MaxAttempts int             `json:"maxAttempts"`
	Worker      json.RawMessage `json:"worker"` // set: a service of the plugin pulls it, not the host half
	Client      bool            `json:"client"`
}

// WebhookDecl is a webhook of contributes.webhooks: each delivery
// enqueues Job.
type WebhookDecl struct {
	ID  string `json:"id"`
	Job string `json:"job"`
}

var (
	pluginID  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	semverish = regexp.MustCompile(`^\d+\.\d+\.\d+([-+][0-9A-Za-z.+-]*)?$`)
)

// ValidID checks a plugin id: lowercase letters, digits and -, starting
// with a letter, at most 40 long. "rookery" is Rookery's own.
func ValidID(id string) error {
	if !pluginID.MatchString(id) || id == "rookery" {
		return fmt.Errorf("plugin id %q: lowercase letters, digits and -, starting with a letter: %w", id, api.ErrInvalid)
	}
	return nil
}

// ParseManifest reads plugin.json.
func ParseManifest(b []byte) (*Manifest, error) {
	m := &Manifest{}
	if err := json.Unmarshal(b, m); err != nil {
		return nil, fmt.Errorf("plugin.json: %v: %w", err, api.ErrInvalid)
	}
	m.Raw = b
	if err := ValidID(m.ID); err != nil {
		return nil, err
	}
	if !semverish.MatchString(m.Version) {
		return nil, fmt.Errorf("plugin %s: version %q is not a semantic version: %w", m.ID, m.Version, api.ErrInvalid)
	}
	for _, e := range []string{m.Host, m.Client} {
		if e != "" && (filepath.IsAbs(e) || strings.HasPrefix(filepath.Clean(e), "..")) {
			return nil, fmt.Errorf("plugin %s: entry %q is outside its folder: %w", m.ID, e, api.ErrInvalid)
		}
	}
	seen := map[string]bool{}
	for _, j := range m.Contributes.Jobs {
		if !strings.HasPrefix(j.ID, m.ID+".") || len(j.ID) == len(m.ID)+1 {
			return nil, fmt.Errorf("plugin %s: job %q must be named %s.<name>: %w", m.ID, j.ID, m.ID, api.ErrInvalid)
		}
		if seen[j.ID] {
			return nil, fmt.Errorf("plugin %s: job %s is declared twice: %w", m.ID, j.ID, api.ErrInvalid)
		}
		seen[j.ID] = true
	}
	for _, w := range m.Contributes.Webhooks {
		if !seen[w.Job] {
			return nil, fmt.Errorf("plugin %s: webhook %s enqueues %q, which is not one of its jobs: %w", m.ID, w.ID, w.Job, api.ErrInvalid)
		}
	}
	for _, s := range m.Provides.Services {
		if !pluginID.MatchString(s) {
			return nil, fmt.Errorf("plugin %s: service name %q: %w", m.ID, s, api.ErrInvalid)
		}
	}
	return m, nil
}

// ReadManifest reads dir/plugin.json.
func ReadManifest(dir string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, "plugin.json"))
	if err != nil {
		return nil, fmt.Errorf("plugin folder %s: %w", dir, err)
	}
	return ParseManifest(b)
}

// HostJobs are the jobs the host half runs.
func (m *Manifest) HostJobs() []JobDecl {
	var out []JobDecl
	for _, j := range m.Contributes.Jobs {
		if len(j.Worker) == 0 || string(j.Worker) == "null" {
			out = append(out, j)
		}
	}
	return out
}

// Webhook finds a webhook by its name, the part of its id after the
// plugin's.
func (m *Manifest) Webhook(name string) (WebhookDecl, bool) {
	for _, w := range m.Contributes.Webhooks {
		if w.ID == m.ID+"."+name || w.ID == name {
			return w, true
		}
	}
	return WebhookDecl{}, false
}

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

// Package plugindef is what a plugin declares: its manifest (plugin.json)
// and its definition (plugin.ts, rookery.plugin@1 PluginDefinition as
// the sandbox evaluates it). Both are data, which the domain reads too.
package plugindef

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/aiviarium/rookery/platform/api"
)

// APIVersion is the version of Rookery's plugin API, which a manifest's
// requires.rookery is a range of.
const APIVersion = "1.1.0"

// ErrIncompatibleRookery reports that a plugin manifest requires a newer
// Rookery plugin API version or capability than this release supports.
var ErrIncompatibleRookery = fmt.Errorf("%w: incompatible rookery", api.ErrPrecondition)

// Capabilities lists the optional/versioned Rookery plugin capabilities this
// release provides, which plugin.json's requires.capabilities may require.
var Capabilities = map[string]bool{
	"plugin-sources": true, // rookery_plugin_source_kind / _location / _commit feature vars
}

// ManifestSchema is the JSON Schema of plugin.json, for editors.
// ParseManifest checks the same rules in Go.
//
//go:embed plugin.schema.json
var ManifestSchema []byte

// Manifest is plugin.json. Raw is the file as read.
type Manifest struct {
	// Schema names the JSON Schema, for editors.
	Schema      string   `json:"$schema,omitempty"`
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description,omitempty"`
	License     string   `json:"license,omitempty"`
	Requires    Requires `json:"requires"`
	Entry       Entry    `json:"entry"`
	Permissions []string `json:"permissions,omitempty"`

	Raw []byte `json:"-"`
}

// Requires are the version ranges and capabilities a plugin needs.
type Requires struct {
	// Rookery is a range of APIVersion; "" takes any.
	Rookery string `json:"rookery,omitempty"`
	// Capabilities names Rookery capabilities this plugin needs, such as
	// plugin-sources.
	Capabilities []string `json:"capabilities,omitempty"`
	// Plugins are other plugins by id, each with a range of versions.
	Plugins map[string]string `json:"plugins,omitempty"`
}

// Entry are a plugin's entry points, relative to its folder.
type Entry struct {
	Definition string `json:"definition"`
	Server     string `json:"server,omitempty"`
	Client     string `json:"client,omitempty"`
}

// Permissions a manifest may ask for, each in plain words for the review.
var Permissions = map[string]string{
	"machines:apply": "run its features as root on the hosts whose profiles list them",
	"data":           "keep rows in its own collections",
	"sql":            "run SQL in its own database schema",
	"sql:direct":     "hand out database credentials for its own schema",
	"storage":        "keep values in its own storage",
	"jobs":           "run jobs of its own kinds",
	"webhooks":       "take webhook deliveries from outside",
	"secrets:read":   "read the secrets it is given",
	"hosts:view":     "see the hosts and their state",
	"people:view":    "see the installation's people and groups",
}

var (
	pluginID     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	capabilityID = regexp.MustCompile(`^[a-z][a-z0-9._:-]{0,63}$`)
	semverish    = regexp.MustCompile(`^\d+\.\d+\.\d+([-+][0-9A-Za-z.+-]*)?$`)
)

// ValidID checks a plugin id: lowercase letters, digits and -, starting
// with a letter, at most 40 long. "rookery" is Rookery's own.
func ValidID(id string) error {
	if !pluginID.MatchString(id) || id == "rookery" {
		return fmt.Errorf("plugin id %q: lowercase letters, digits and -, starting with a letter: %w", id, api.ErrInvalid)
	}
	return nil
}

// ParseManifestSyntax reads and validates plugin.json's structure, entry
// paths, permissions and requirement syntax without checking whether this
// Rookery satisfies requires.rookery or requires.capabilities.
func ParseManifestSyntax(b []byte) (*Manifest, error) {
	m := &Manifest{}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(m); err != nil {
		return nil, fmt.Errorf("plugin.json: %v: %w", err, api.ErrInvalid)
	}
	if d.More() {
		return nil, fmt.Errorf("plugin.json: more than one JSON value: %w", api.ErrInvalid)
	}
	m.Raw = b
	if err := ValidID(m.ID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(m.Name) == "" {
		return nil, fmt.Errorf("plugin %s: plugin.json has no name: %w", m.ID, api.ErrInvalid)
	}
	if m.Entry.Definition == "" {
		return nil, fmt.Errorf("plugin %s: plugin.json has no entry.definition: %w", m.ID, api.ErrInvalid)
	}
	for _, p := range m.Permissions {
		if _, ok := Permissions[p]; !ok {
			return nil, fmt.Errorf("plugin %s: %q is not a permission: %w", m.ID, p, api.ErrInvalid)
		}
	}
	if !semverish.MatchString(m.Version) {
		return nil, fmt.Errorf("plugin %s: version %q is not a semantic version: %w", m.ID, m.Version, api.ErrInvalid)
	}
	for _, e := range []string{m.Entry.Definition, m.Entry.Server, m.Entry.Client} {
		if e != "" && (filepath.IsAbs(e) || strings.HasPrefix(filepath.Clean(e), "..")) {
			return nil, fmt.Errorf("plugin %s: entry %q is outside its folder: %w", m.ID, e, api.ErrInvalid)
		}
	}
	if m.Requires.Rookery != "" {
		if _, err := InRange(APIVersion, m.Requires.Rookery); err != nil {
			return nil, fmt.Errorf("plugin %s: requires.rookery: %v: %w", m.ID, err, api.ErrInvalid)
		}
	}
	seenCaps := map[string]bool{}
	for _, c := range m.Requires.Capabilities {
		if !capabilityID.MatchString(c) {
			return nil, fmt.Errorf("plugin %s: requires.capabilities: %q is not a capability name: %w", m.ID, c, api.ErrInvalid)
		}
		if seenCaps[c] {
			return nil, fmt.Errorf("plugin %s: requires.capabilities names %q twice: %w", m.ID, c, api.ErrInvalid)
		}
		seenCaps[c] = true
	}
	for id, r := range m.Requires.Plugins {
		if err := ValidID(id); err != nil {
			return nil, fmt.Errorf("plugin %s: requires.plugins: %w", m.ID, err)
		}
		if _, err := InRange("0.0.0", r); err != nil {
			return nil, fmt.Errorf("plugin %s: requires.plugins.%s: %v: %w", m.ID, id, err, api.ErrInvalid)
		}
	}
	return m, nil
}

// CheckRookery verifies that this Rookery satisfies the manifest's required
// Rookery plugin API range and capabilities, returning an error wrapping
// ErrIncompatibleRookery (and api.ErrPrecondition) if not.
func (m *Manifest) CheckRookery() error {
	var problems []string
	if m.Requires.Rookery != "" {
		ok, err := InRange(APIVersion, m.Requires.Rookery)
		if err != nil {
			return fmt.Errorf("plugin %s: requires.rookery: %v: %w", m.ID, err, api.ErrInvalid)
		}
		if !ok {
			problems = append(problems, fmt.Sprintf("plugin %s needs Rookery's plugin API %s, and this Rookery has %s", m.ID, m.Requires.Rookery, APIVersion))
		}
	}
	var missing []string
	for _, c := range m.Requires.Capabilities {
		if !Capabilities[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) == 1 {
		problems = append(problems, fmt.Sprintf("plugin %s requires Rookery capability %q, which this Rookery does not support", m.ID, missing[0]))
	} else if len(missing) > 1 {
		problems = append(problems, fmt.Sprintf("plugin %s requires Rookery capabilities %s, which this Rookery does not support", m.ID, strings.Join(missing, ", ")))
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s: %w", strings.Join(problems, "; "), ErrIncompatibleRookery)
	}
	return nil
}

// ParseManifest reads and checks plugin.json: no unknown fields, an id,
// a name, a version, a definition, known permissions, and compatible Rookery
// requirements.
func ParseManifest(b []byte) (*Manifest, error) {
	m, err := ParseManifestSyntax(b)
	if err != nil {
		return nil, err
	}
	if err := m.CheckRookery(); err != nil {
		return nil, err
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

// Allows reports whether the manifest asks for a permission.
func (m *Manifest) Allows(p string) bool {
	for _, x := range m.Permissions {
		if x == p {
			return true
		}
	}
	return false
}

// CheckDefinition checks a definition against its manifest: what it
// contributes needs the permission for it, and its webhooks enqueue jobs
// of the plugin's own kinds.
func (m *Manifest) CheckDefinition(d *Definition) error {
	need := func(p, what string) error {
		if !m.Allows(p) {
			return fmt.Errorf("plugin %s has %s, which needs the permission %s in plugin.json: %w", m.ID, what, p, api.ErrInvalid)
		}
		return nil
	}
	if len(d.Features) > 0 {
		if err := need("machines:apply", "host features"); err != nil {
			return err
		}
	}
	if len(d.Collections) > 0 {
		if err := need("data", "collections"); err != nil {
			return err
		}
	}
	if len(d.Webhooks) > 0 {
		if err := need("webhooks", "webhooks"); err != nil {
			return err
		}
	}
	if len(d.Schedules) > 0 {
		if err := need("jobs", "schedules"); err != nil {
			return err
		}
	}
	if len(d.SpaceKinds) > 0 {
		if err := need("data", "kinds of space"); err != nil {
			return err
		}
	}
	own := func(kind string) bool { return strings.HasPrefix(kind, m.ID+".") && len(kind) > len(m.ID)+1 }
	for _, x := range d.Schedules {
		if !own(x.Job) {
			return fmt.Errorf("plugin %s: schedule %s starts %q, which is not a job kind of its own (%s.<name>): %w", m.ID, x.Name, x.Job, m.ID, api.ErrInvalid)
		}
	}
	for _, c := range d.Collections {
		if e := c.Entity; e != nil && e.Scheme != m.ID && !own(e.Scheme) {
			return fmt.Errorf("plugin %s: collection %s's entities have the scheme %q, which is not %s or %s.<name>: %w", m.ID, c.Name, e.Scheme, m.ID, m.ID, api.ErrInvalid)
		}
	}
	if d.Settings != "" {
		if _, err := Struct(d.Types, d.Settings); err != nil {
			return fmt.Errorf("plugin %s: its settings: %w", m.ID, err)
		}
	}
	for _, c := range d.Connections {
		if _, err := Struct(d.Types, c.Config); err != nil {
			return fmt.Errorf("plugin %s: connection type %s: %w", m.ID, c.Name, err)
		}
	}
	for _, w := range d.Webhooks {
		if !strings.HasPrefix(w.Job, m.ID+".") || len(w.Job) == len(m.ID)+1 {
			return fmt.Errorf("plugin %s: webhook %s enqueues %q, which is not a job kind of its own (%s.<name>): %w", m.ID, w.Name, w.Job, m.ID, api.ErrInvalid)
		}
	}
	for _, f := range d.Features {
		for _, r := range f.Requires {
			p, _, ok := strings.Cut(r, "/")
			if !ok {
				return fmt.Errorf("plugin %s: feature %s requires %q, which is not plugin/feature: %w", m.ID, f.ID, r, api.ErrInvalid)
			}
			if _, dep := m.Requires.Plugins[p]; p != m.ID && !dep {
				return fmt.Errorf("plugin %s: feature %s requires %s of a plugin requires.plugins does not name: %w", m.ID, f.ID, r, api.ErrInvalid)
			}
		}
	}
	return nil
}

// Webhook finds a webhook of a definition by name.
func (d *Definition) Webhook(name string) (WebhookDef, bool) {
	for _, w := range d.Webhooks {
		if w.Name == name {
			return w, true
		}
	}
	return WebhookDef{}, false
}

// InRange reports whether version is in rng: comparators (>=, >, <=, <,
// =, ^ or ~ before a version) separated by spaces, or *, all of which
// hold.
func InRange(version, rng string) (bool, error) {
	v, err := semver(version)
	if err != nil {
		return false, err
	}
	fields := strings.Fields(rng)
	if len(fields) == 0 {
		return false, fmt.Errorf("the range %q is empty", rng)
	}
	for _, c := range fields {
		if c == "*" {
			continue
		}
		op := c[:len(c)-len(strings.TrimLeft(c, "<>=^~"))]
		w, err := semver(strings.TrimPrefix(c, op))
		if err != nil {
			return false, fmt.Errorf("the range %q: %v", rng, err)
		}
		cmp := compare(v, w)
		var ok bool
		switch op {
		case ">=":
			ok = cmp >= 0
		case ">":
			ok = cmp > 0
		case "<=":
			ok = cmp <= 0
		case "<":
			ok = cmp < 0
		case "=", "":
			ok = cmp == 0
		case "^":
			ok = cmp >= 0 && (v[0] == w[0] && (w[0] > 0 || v[1] == w[1]))
		case "~":
			ok = cmp >= 0 && v[0] == w[0] && v[1] == w[1]
		default:
			return false, fmt.Errorf("the range %q: %q is not a comparator", rng, c)
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func semver(s string) ([3]int, error) {
	var out [3]int
	core, _, _ := strings.Cut(strings.SplitN(s, "+", 2)[0], "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return out, fmt.Errorf("%q is not a version such as 1.2.3", s)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, fmt.Errorf("%q is not a version such as 1.2.3", s)
		}
		out[i] = n
	}
	return out, nil
}

func compare(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

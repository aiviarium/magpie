package release

import (
	"context"
	"time"

	"github.com/aiviarium/sparrow/go/compat"

	"github.com/aiviarium/magpie/api"
)

// Check is what the last look at the release source found.
type Check struct {
	Latest  string
	Notes   string
	Checked time.Time
	Problem string
	// Manifest is the latest release's release.json, read when the
	// release was first seen; ManifestProblem why it could not be.
	Manifest        []byte
	ManifestProblem string
}

// ReleaseManifest is the latest release's manifest, or why there is none.
func (c Check) ReleaseManifest() (*compat.Manifest, string) {
	if len(c.Manifest) == 0 {
		if c.ManifestProblem == "" {
			return nil, "its release.json was not read yet"
		}
		return nil, c.ManifestProblem
	}
	m, err := compat.ParseManifest(c.Manifest)
	if err != nil {
		return nil, err.Error()
	}
	return m, ""
}

// Newer reports whether the latest release is newer than running.
func (c Check) Newer(running string) bool { return c.Latest != "" && Newer(c.Latest, running) }

func key(k string) api.StorageKey {
	return api.StorageKey{Namespace: api.MagpieNamespace, Scope: api.StorageGlobal, Key: k}
}

var checkKey, autoUpgradeKey = key("release/check"), key("release/autoUpgrade")

// LastCheck is the check Look recorded last.
func LastCheck(ctx context.Context, st api.Storage) (Check, error) {
	e, err := st.Get(ctx, checkKey)
	if err != nil || e == nil {
		return Check{}, err
	}
	v, _ := e.Value.(api.Values)
	var c Check
	c.Latest, _ = v["latest"].(string)
	c.Notes, _ = v["notes"].(string)
	c.Problem, _ = v["problem"].(string)
	if m, _ := v["manifest"].(string); m != "" {
		c.Manifest = []byte(m)
	}
	c.ManifestProblem, _ = v["manifestProblem"].(string)
	if ms, ok := v["checkedAt"].(int64); ok {
		c.Checked = time.UnixMilli(ms).UTC()
	}
	return c, nil
}

// Look reads the source's newest release, with its manifest when it is
// new, and records what it found; a source that does not answer is a
// Problem, not an error.
func Look(ctx context.Context, st api.Storage, s Source, now time.Time) (Check, error) {
	c, err := LastCheck(ctx, st)
	if err != nil {
		return c, err
	}
	c.Checked = now.UTC().Truncate(time.Millisecond)
	tag, notes, lerr := s.Latest(ctx)
	if lerr != nil {
		c.Problem = lerr.Error()
	} else {
		if tag != c.Latest || len(c.Manifest) == 0 {
			c.Manifest, c.ManifestProblem = nil, ""
			if b, _, err := s.Manifest(ctx, tag); err != nil {
				c.ManifestProblem = err.Error()
			} else {
				c.Manifest = b
			}
		}
		c.Latest, c.Notes, c.Problem = tag, notes, ""
	}
	_, err = st.Set(ctx, checkKey, api.Values{"latest": c.Latest, "notes": c.Notes, "problem": c.Problem, "checkedAt": c.Checked.UnixMilli(),
		"manifest": string(c.Manifest), "manifestProblem": c.ManifestProblem}, nil)
	return c, err
}

// AutoUpgrade reports whether the server upgrades itself; off by default.
func AutoUpgrade(ctx context.Context, st api.Storage) (bool, error) {
	e, err := st.Get(ctx, autoUpgradeKey)
	if err != nil || e == nil {
		return false, err
	}
	v, _ := e.Value.(api.Values)
	on, _ := v["on"].(bool)
	return on, nil
}

// SetAutoUpgrade turns upgrading by itself on or off.
func SetAutoUpgrade(ctx context.Context, st api.Storage, on bool) error {
	_, err := st.Set(ctx, autoUpgradeKey, api.Values{"on": on}, nil)
	return err
}

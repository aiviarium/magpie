// Package release is what a Magpie release says about itself: its
// manifest, release.json, which `magpie version --json` prints and every
// release publishes beside its files.
package release

import (
	"runtime/debug"
	"strings"

	"github.com/aiviarium/sparrow/go/adminiface"
	"github.com/aiviarium/sparrow/go/compat"
	"github.com/aiviarium/sparrow/go/session"

	"github.com/aiviarium/magpie/interfaces"
)

// Component is Magpie's name in release manifests.
const Component = "magpie"

// devVersion stands in for a build that is not a release, such as one made
// by go build, which says dev.
const devVersion = "0.0.0-dev"

// noCommit stands in for the commit of a build that records none.
const noCommit = "0000000000000000000000000000000000000000"

// Manifest is this program's release manifest (release.json): every
// interface it serves and the Sparrow protocol, and what it needs of a
// hub: the protocol, and the administration interface whose slice facets
// it controls its slice through. Each requirement is the caret of the
// version it was built with. version is the program's own, and commit the
// one it was built from; a build that has neither says 0.0.0-dev and forty
// zeros.
func Manifest(version, commit string) *compat.Manifest {
	m := &compat.Manifest{Schema: compat.SchemaVersion, Component: Component,
		Version: ManifestVersion(version), Commit: buildCommit(commit),
		Provides: map[string]string{}, Requires: map[string]string{}}
	for _, d := range append(interfaces.All(), interfaces.Directory) {
		m.Provides[d.Name] = d.Version
	}
	protocol := compat.ProtocolVersion(session.ProtocolVersion)
	m.Provides["sparrow.protocol"] = protocol
	m.Requires["sparrow.protocol"] = "^" + protocol
	m.Requires[adminiface.Name] = "^" + adminiface.Version
	return m
}

// ManifestVersion is a program's version as a manifest writes it: without
// a leading v, and 0.0.0-dev for one that is not a version.
func ManifestVersion(v string) string {
	v = strings.TrimPrefix(v, "v")
	if _, err := compat.ParseVersion(v); err != nil {
		return devVersion
	}
	return v
}

// buildCommit is the commit set at link time, else the one Go recorded
// from the checkout it built in.
func buildCommit(commit string) string {
	if isCommit(commit) {
		return commit
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && isCommit(s.Value) {
				return s.Value
			}
		}
	}
	return noCommit
}

func isCommit(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

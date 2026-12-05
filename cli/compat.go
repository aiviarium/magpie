package cli

import (
	"errors"
	"fmt"

	"github.com/aiviarium/sparrow/go/compat"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/session"

	"github.com/aiviarium/magpie/interfaces"
	"github.com/aiviarium/magpie/release"
)

// calls are the interfaces the command line calls on a server.
var calls = []*interfaces.Def{interfaces.Server}

// serverProblems checks the interfaces the command line calls against the
// facets of a schema, by name and range. A facet that is not there is
// left to the command, which says why; another major version is a problem
// only when no facet of the wanted one is there.
func serverProblems(s *schema.Schema) []compat.Problem {
	known := make([]compat.KnownDocument, 0, len(calls))
	for _, d := range calls {
		known = append(known, compat.KnownDocument{Hash: d.Hash(), Name: d.Name, Version: d.Version})
	}
	var out []compat.Problem
	for _, d := range calls {
		res, err := compat.FacetsImplementing(s, d.Name, "^"+d.Version, known)
		if err != nil {
			continue
		}
		for _, p := range res.Problems {
			if p.Kind == compat.Missing || len(res.Matches) > 0 && p.Kind != compat.OlderMinor {
				continue
			}
			out = append(out, p)
		}
	}
	return out
}

// errIncompatible fails a command after the problems were printed.
var errIncompatible = errors.New("this command line and the server can't work together; see above")

// checkServer prints each problem with what to run, and fails only for an
// error: a warning leaves the command to go on.
func checkServer(e *Env, s *session.Session) error {
	st := s.PeerSchema()
	if st == nil {
		return nil
	}
	self := compat.Self{Name: release.Component, Version: release.ManifestVersion(e.Version)}
	failed := false
	for _, p := range serverProblems(st.Schema()) {
		fmt.Fprintln(e.Stderr, "magpie:", compat.Message(self, p, ""))
		if p.Kind == compat.NewerMajor {
			fmt.Fprintln(e.Stderr, "  Install a newer magpie (install.sh) to update this command line.")
		} else {
			fmt.Fprintln(e.Stderr, "  Run `magpie server upgrade` to upgrade the server.")
		}
		if p.Severity == compat.Error {
			failed = true
		}
	}
	if failed {
		return errIncompatible
	}
	return nil
}

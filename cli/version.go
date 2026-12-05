package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/aiviarium/magpie/release"
)

func runVersion(_ context.Context, e *Env, args []string) error {
	fs := flags(e, "version")
	asJSON := fs.Bool("json", false, "print the release manifest, release.json: what this program provides and requires")
	if err := parse(fs, args); err != nil {
		return err
	}
	if !*asJSON {
		fmt.Fprintln(e.Stdout, "magpie", e.Version)
		return nil
	}
	b, err := json.MarshalIndent(release.Manifest(e.Version, e.Commit), "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(e.Stdout, string(b))
	return nil
}

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiviarium/sparrow/go/compat"
)

func run(args ...string) (code int, stdout, stderr string) {
	var o, e bytes.Buffer
	code = Run(context.Background(), &Env{Stdout: &o, Stderr: &e, Version: "0.4.0", Commit: "4f1c9ab04f1c9ab04f1c9ab04f1c9ab04f1c9ab0"}, args)
	return code, o.String(), e.String()
}

func TestVersion(t *testing.T) {
	if code, out, _ := run("--version"); code != 0 || out != "magpie 0.4.0\n" {
		t.Fatalf("--version: %d %q", code, out)
	}
	if code, out, _ := run("version"); code != 0 || out != "magpie 0.4.0\n" {
		t.Fatalf("version: %d %q", code, out)
	}
	code, out, _ := run("version", "--json")
	if code != 0 {
		t.Fatal(code)
	}
	m, err := compat.ParseManifest([]byte(out))
	if err != nil || m.Component != "magpie" || m.Version != "0.4.0" {
		t.Fatalf("version --json: %v %+v", err, m)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
}

func TestUsage(t *testing.T) {
	if code, _, errs := run(); code != 2 || !strings.Contains(errs, "Usage: magpie") {
		t.Fatalf("no command: %d %q", code, errs)
	}
	if code, _, errs := run("nosuch"); code != 2 || !strings.Contains(errs, `no command "nosuch"`) {
		t.Fatalf("an unknown command: %d %q", code, errs)
	}
	if code, _, _ := run("version", "extra"); code != 2 {
		t.Fatalf("an extra argument: %d", code)
	}
	if code, out, _ := run("help", "version"); code != 0 || !strings.Contains(out, "-json") {
		t.Fatalf("help version: %d %q", code, out)
	}
	if code, out, _ := run("help", "--markdown"); code != 0 || !strings.Contains(out, "## magpie version") || !strings.Contains(out, "`--json`") {
		t.Fatalf("help --markdown: %d %q", code, out)
	}
	if code, out, errs := run("help", "server", "backup"); code != 0 || !strings.Contains(out, "--out") {
		t.Fatalf("help server backup: %d %q %q", code, out, errs)
	}
	if code, _, _ := run("server", "restore"); code != 2 {
		t.Fatalf("a restore without a backup: %d", code)
	}
	if code, _, _ := run("server", "backup", "extra"); code != 2 {
		t.Fatalf("a backup with an argument: %d", code)
	}
}

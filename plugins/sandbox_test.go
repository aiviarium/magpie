package plugins_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiviarium/rookery/interfaces/idl"
	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/rookery/platform/exthost"
	"github.com/aiviarium/rookery/platform/plugins"
)

func sandbox(t *testing.T) plugins.Sandbox {
	t.Helper()
	bun, err := exthost.FindBun()
	if err != nil {
		t.Skip(err)
	}
	return plugins.Sandbox{Bun: bun, Dir: t.TempDir()}
}

func writePlugin(t *testing.T, definition string) string {
	t.Helper()
	dir := t.TempDir()
	m := `{"id":"demo","name":"Demo","version":"1.0.0","entry":{"definition":"plugin.ts"},"permissions":["machines:apply"]}`
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.ts"), []byte(definition), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

const engine = `import { action, definePlugin, feature, t, ui } from "@rookery/sdk"
export default definePlugin({
  features: [feature("engine", {
    label: "Engine", hostTypes: ["nest"], tasks: "tasks/engine.yml",
    config: t.struct({ sysbox: ui(t.bool, { label: "Sysbox", default: false }) }),
    offers: [{ type: "box", label: "Box" }],
    actions: { status: action({ label: "Status", account: "root", extends: ["status"] }) },
  })],
})
export const migrate = (_f: string, _from: string, c: Record<string, unknown>) => ({ sysbox: c.sysbox === "yes" })
`

func TestSandboxEvaluatesADefinition(t *testing.T) {
	s := sandbox(t)
	ctx := context.Background()
	m, d, err := s.Read(ctx, writePlugin(t, engine))
	if err != nil {
		t.Fatal(err)
	}
	f, ok := d.Feature("engine")
	if !ok || f.Label != "Engine" || len(f.HostTypes) != 1 || f.HostTypes[0] != "nest" || f.Offers[0].Type != "box" || !d.Migrates {
		t.Fatalf("%+v", d)
	}
	cfg := plugindef.ConfigType(f.Facet)
	if cfg == nil || len(cfg.Fields) != 1 || plugindef.AnnotationText(cfg.Fields[0].Annotations, "rookery.ui.label") != "Sysbox" {
		t.Fatalf("config %+v", cfg)
	}
	if a := f.Actions(); len(a) != 1 || plugindef.AnnotationText(a[0].Annotations, "sparrow.level") != "manage" {
		t.Fatalf("actions %+v", a)
	}
	again, err := plugindef.DecodeDefinition(d.Encoded)
	if err != nil || len(again.Features) != 1 {
		t.Fatalf("%v %+v", err, again)
	}
	out, err := s.Migrate(ctx, writePlugin(t, engine), m, "engine", "0.9.0", map[string]any{"sysbox": "yes"})
	if err != nil || out["sysbox"] != true {
		t.Fatalf("migrate: %v %v", out, err)
	}
}

// A definition declares; one that reaches for the network or for files
// fails, and one that never finishes is stopped.
func TestSandboxRefusesWhatADefinitionMayNotDo(t *testing.T) {
	s := sandbox(t)
	s.Timeout = time.Second
	for name, c := range map[string]struct{ src, want string }{
		"network": {`import { definePlugin } from "@rookery/sdk"
await fetch("http://192.0.2.1/")
export default definePlugin({})`, "may not use fetch"},
		"files": {`import { readFileSync } from "node:fs"
import { definePlugin } from "@rookery/sdk"
export default definePlugin({ features: [{ id: "x", label: readFileSync("/etc/hostname", "utf8") }] })`, "may import only @rookery/sdk"},
		"files through Bun": {`import { definePlugin } from "@rookery/sdk"
const text = await Bun.file("/etc/hostname").text()
export default definePlugin({ features: [{ id: "x", label: text }] })`, "may not use Bun.file"},
		"processes": {`import { definePlugin } from "@rookery/sdk"
Bun.spawnSync(["true"])
export default definePlugin({})`, "may not use Bun.spawnSync"},
		"time": {`import { definePlugin } from "@rookery/sdk"
while (true) {}
export default definePlugin({})`, "did not finish"},
		"no definition": {`export default 1`, "definePlugin"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := s.Read(context.Background(), writePlugin(t, c.src))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}

// A definition sees no environment.
func TestSandboxHasNoEnvironment(t *testing.T) {
	t.Setenv("ROOKERY_SECRET_PROBE", "leaked")
	_, d, err := sandbox(t).Read(context.Background(), writePlugin(t, `import { definePlugin, feature } from "@rookery/sdk"
export default definePlugin({ features: [feature("x", { label: "<" + (process.env.ROOKERY_SECRET_PROBE ?? "") + (process.env.PATH ?? "") + ">" })] })`))
	if err != nil || d.Features[0].Label != "<>" {
		t.Fatalf("%v %+v", err, d)
	}
}

// A definition's contributions need the manifest's permissions.
func TestSandboxChecksPermissions(t *testing.T) {
	s := sandbox(t)
	dir := writePlugin(t, engine)
	m := `{"id":"demo","name":"Demo","version":"1.0.0","entry":{"definition":"plugin.ts"}}`
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Read(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "machines:apply") {
		t.Fatal(err)
	}
}

// A plugin.ts names its interface documents' files; Rookery reads them
// after it, so they are kept and reviewed with the definition.
func TestSandboxReadsInterfaceDocuments(t *testing.T) {
	s := sandbox(t)
	b := idl.New("demo.agents", "1.0.0")
	b.Service(0, "Agents", "Agents on a host.").Method(0, "list", idl.Unit, idl.List(idl.String), "The agents' names.")
	i, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := i.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	dir := writePlugin(t, `import { definePlugin, feature } from "@rookery/sdk"
export default definePlugin({
  features: [feature("agents", { label: "Agents", service: { command: ["demo-agents", "--stdio"], facets: ["agents"] } })],
  interfaces: ["interfaces/agents.cbor"],
})`)
	if err := os.MkdirAll(filepath.Join(dir, "interfaces"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "interfaces", "agents.cbor"), doc, 0o644); err != nil {
		t.Fatal(err)
	}
	_, d, err := s.Read(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Interfaces) != 1 || !bytes.Equal(d.Interfaces[0].Document, doc) {
		t.Fatalf("interfaces %+v", d.Interfaces)
	}
	if svc := d.Features[0].Service; svc == nil || svc.Account != "agent" || svc.Facets[0] != "agents" {
		t.Fatalf("service %+v", svc)
	}

	// A file that is not a document is refused.
	if err := os.WriteFile(filepath.Join(dir, "interfaces", "agents.cbor"), []byte("not a document"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Read(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "agents.cbor") {
		t.Fatalf("got %v", err)
	}
}

// What the worker's own checks have to stop, tried the ways around them
// (the jail is the second wall; the jail's tests are in jail_test.go).
func TestSandboxRefusesTheBypasses(t *testing.T) {
	s := sandbox(t)
	s.Timeout = 3 * time.Second
	const head = `import { definePlugin } from "@rookery/sdk"` + "\n"
	const tail = "\nexport default definePlugin({})"
	for name, body := range map[string]string{
		"Function constructor":    `(() => {}).constructor("return 1")()`,
		"computed Bun":            `(globalThis as any)["Bu" + "n"].spawnSync(["true"])`,
		"self.Bun":                `(self as any).Bun.file("/etc/hostname").text()`,
		"getBuiltinModule":        `process.getBuiltinModule("node:child_process").spawnSync("true")`,
		"dynamic import by parts": `const m = await import("node:" + "fs"); m.readFileSync("/etc/hostname")`,
		"network":                 `await fetch("http://192.0.2.1/")`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := s.Read(context.Background(), writePlugin(t, head+body+tail)); err == nil {
				t.Fatal("the definition was evaluated")
			}
		})
	}
	t.Run("link to a host file", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "secret.ts")
		if err := os.WriteFile(outside, []byte(`export const secret = "host file"`), 0o644); err != nil {
			t.Fatal(err)
		}
		dir := writePlugin(t, head+`import { secret } from "./linked"`+"\nexport default definePlugin({ features: [{ id: \"x\", label: secret }] as never })")
		if err := os.Symlink(outside, filepath.Join(dir, "linked.ts")); err != nil {
			t.Fatal(err)
		}
		_, _, err := s.Read(context.Background(), dir)
		if err == nil || !strings.Contains(err.Error(), "outside the plugin's folder") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("link to a directory", func(t *testing.T) {
		dir := writePlugin(t, head+`export default definePlugin({})`)
		if err := os.Symlink("/etc", filepath.Join(dir, "etc")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Read(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "outside the plugin's folder") {
			t.Fatalf("got %v", err)
		}
	})
}

// The plugin's folder is read-only in the jail, and its files stay as they were.
func TestSandboxLeavesTheFolderAlone(t *testing.T) {
	s := sandbox(t)
	dir := writePlugin(t, engine)
	before, _ := os.ReadDir(dir)
	if _, _, err := s.Read(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadDir(dir)
	if len(before) != len(after) {
		t.Fatalf("%v then %v", before, after)
	}
}

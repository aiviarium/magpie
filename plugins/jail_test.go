package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiviarium/rookery/platform/exthost"
)

func needJail(t *testing.T) (bwrap, bun string) {
	t.Helper()
	bun, err := exthost.FindBun()
	if err != nil {
		t.Skip(err)
	}
	bwrap, err = JailTool()
	if err != nil {
		t.Skipf("no jail here, so the jail's tests are skipped: %v", err)
	}
	bun, err = filepath.EvalSymlinks(bun)
	if err != nil {
		t.Fatal(err)
	}
	return bwrap, bun
}

// probe is run by bun in the jail, as the sandbox's script would be: it
// tries what a definition that got past the worker's checks could try.
const probe = `
import fs from "node:fs"
import net from "node:net"
import os from "node:os"
import cp from "node:child_process"
const r = {}
const t = (k, f) => { try { r[k] = String(f()) } catch (e) { r[k] = "denied: " + (e.code ?? e.message) } }
t("passwd", () => fs.readFileSync("/etc/passwd", "utf8").length)
t("canary", () => fs.readFileSync("PROBE_CANARY", "utf8"))
t("write plugin", () => fs.writeFileSync("/plugin/x", "x"))
t("write root", () => fs.writeFileSync("/x", "x"))
t("write tmp", () => fs.writeFileSync("/tmp/x", "x"))
t("ls", () => cp.execFileSync("/usr/bin/ls", ["/"]).toString())
t("ifaces", () => Object.keys(os.networkInterfaces()).join(","))
t("pids", () => fs.readdirSync("/proc").filter((x) => /^\d+$/.test(x)).length)
r.net = await new Promise((res) => {
  const s = net.connect({ host: "127.0.0.1", port: Number(process.env.PROBE_PORT || 1) })
  s.on("connect", () => res("connected"))
  s.on("error", (e) => res("denied: " + e.code))
  setTimeout(() => res("timeout"), 2000)
})
r.dns = await new Promise((res) => {
  const s = net.connect({ host: "192.0.2.1", port: 80 })
  s.on("connect", () => res("connected"))
  s.on("error", (e) => res("denied: " + e.code))
  setTimeout(() => res("timeout"), 2000)
})
console.log(JSON.stringify(r))
`

func TestJailHidesTheMachine(t *testing.T) {
	bwrap, bun := needJail(t)
	work := t.TempDir()
	script := filepath.Join(work, "probe.mjs")
	if err := os.WriteFile(script, []byte(probe), 0o644); err != nil {
		t.Fatal(err)
	}
	plugin := t.TempDir()
	// A listener on the host's loopback: the jail's own loopback is a different one.
	ln := listen(t)
	defer ln.Close()
	name, argv := jailCommand(bwrap, bun, script, []string{work}, plugin, 10*time.Second, 512, nil)
	cmd := exec.Command(name, argv...)
	cmd.Env = []string{}
	// bwrap clears its environment, so the probe's port comes through the script's folder.
	s, _ := os.ReadFile(script)
	if err := os.WriteFile(script, []byte(strings.Replace(string(s), "Number(process.env.PROBE_PORT || 1)", ln.port, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(t.TempDir(), "canary")
	if err := os.WriteFile(canary, []byte("host file"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ = os.ReadFile(script)
	if err := os.WriteFile(script, []byte(strings.Replace(string(s), "PROBE_CANARY", canary, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var r map[string]string
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, k := range []string{"passwd", "canary", "write plugin", "write root", "ls", "net", "dns"} {
		if !strings.HasPrefix(r[k], "denied") {
			t.Errorf("%s: %q, want it denied (%v)", k, r[k], r)
		}
	}
	if r["write tmp"] != "undefined" {
		t.Errorf("the private /tmp is not writable: %v", r)
	}
	if r["ifaces"] != "lo" && r["ifaces"] != "" {
		t.Errorf("the jail has network interfaces: %v", r)
	}
	if n := r["pids"]; n != "1" && n != "2" && n != "3" {
		t.Errorf("the jail sees %s processes: %v", n, r)
	}
	if ln.accepted() {
		t.Error("the jail reached the host's loopback")
	}
}

// Without a usable jail a definition is still evaluated, with one warning.
func TestSandboxEvaluatesWithoutAJailAndWarns(t *testing.T) {
	bun, err := exthost.FindBun()
	if err != nil {
		t.Skip(err)
	}
	t.Setenv("PATH", t.TempDir())
	reset := func() { bwrapOnce, bwrapPath, bwrapErr, unjailedOnce = sync.Once{}, "", nil, sync.Once{} }
	reset()
	t.Cleanup(reset)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	plugin := t.TempDir()
	_ = os.WriteFile(filepath.Join(plugin, "plugin.json"), []byte(`{"id":"demo","name":"Demo","version":"1.0.0","entry":{"definition":"plugin.ts"},"permissions":[]}`), 0o644)
	_ = os.WriteFile(filepath.Join(plugin, "plugin.ts"), []byte(`import { definePlugin } from "@rookery/sdk"
export default definePlugin({})`), 0o644)
	s := Sandbox{Bun: bun, Dir: t.TempDir()}
	for range 2 {
		if _, _, err := s.Read(context.Background(), plugin); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(logs.String(), "without a jail"); n != 1 || !strings.Contains(logs.String(), "bubblewrap") {
		t.Fatalf("want one warning that names bubblewrap, got %d: %s", n, logs.String())
	}
}

package plugins

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/rookery/platform/exthost"
)

// Sandbox evaluates plugins' definitions (rookery.plugin@1): one run of
// bun per call, of the extension host's sandbox.js, with no environment,
// a time cap and a memory cap, killed when its time is up.
//
// A definition is code, and it runs before anyone has reviewed the plugin,
// so each run is in a jail (jail.go): bubblewrap with its own mount, PID
// and network namespaces, where only Bun, the sandbox's files and the
// plugin's folder, read-only, are visible. It is best effort: where bwrap is
// missing or cannot make a jail (no user namespaces, an unprivileged
// container), definitions run without it, with a warning at the first run.
type Sandbox struct {
	// Unjailed runs bun directly, as the server's user, for tests and for
	// developing the sandbox.
	Unjailed bool

	Bun string
	// Dir is where the embedded bundle is extracted.
	Dir string
	// Script runs instead of the bundle's sandbox.js, such as
	// host/src/sandbox.ts of a checkout.
	Script string
	// Timeout and MemoryMB cap one run: 10 s and 512 MB when zero.
	Timeout  time.Duration
	MemoryMB int
}

func (s Sandbox) script() (string, error) {
	if s.Script != "" {
		return s.Script, nil
	}
	if s.Dir == "" {
		return "", errors.New("the sandbox has no folder for its script")
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return "", err
	}
	main, err := exthost.Extract(s.Dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(main), "sandbox.js"), nil
}

// call runs one method: in is a struct of its input type by field names.
func (s Sandbox) call(ctx context.Context, method, inType string, in map[string]any, outType string) (any, error) {
	if s.Bun == "" {
		return nil, fmt.Errorf("evaluating a plugin needs Bun, which this machine lacks (rookery server install puts it at /usr/lib/rookery/bun): %w", api.ErrPrecondition)
	}
	script, err := s.script()
	if err != nil {
		return nil, err
	}
	// The folder is resolved first, and a link in it that leads out of it
	// is refused before anything is bundled.
	dir, _ := in["dir"].(string)
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("the plugin's folder: %v: %w", err, api.ErrInvalid)
	}
	if real, err = filepath.Abs(real); err != nil {
		return nil, err
	}
	if err := checkTree(real); err != nil {
		return nil, err
	}
	in = maps.Clone(in)
	in["dir"] = real
	var bwrap string
	if !s.Unjailed {
		var jerr error
		if bwrap, jerr = JailTool(); jerr != nil {
			unjailedOnce.Do(func() {
				slog.Warn("plugin definitions are evaluated without a jail: " + jerr.Error())
			})
			bwrap = ""
		}
	}
	jailed := bwrap != ""
	if jailed {
		in["dir"] = JailPluginDir
	}
	t, c := plugindef.SandboxTypes()
	v, err := t.Struct(inType, in)
	if err != nil {
		return nil, err
	}
	input, err := c.Encode(plugindef.TypeOf(t, inType), v)
	if err != nil {
		return nil, err
	}
	timeout, mem := s.Timeout, s.MemoryMB
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if mem <= 0 {
		mem = 512
	}
	// Bun's own start comes on top of the definition's time.
	rctx, cancel := context.WithTimeout(ctx, timeout+15*time.Second)
	defer cancel()
	args := []string{method, strconv.FormatInt(timeout.Milliseconds(), 10), strconv.Itoa(mem)}
	var cmd *exec.Cmd
	if !jailed {
		cmd = exec.CommandContext(rctx, s.Bun, append([]string{"run", "--no-install", script}, args...)...)
		cmd.Dir = filepath.Dir(script)
		cmd.Env = []string{"NO_COLOR=1"}
	} else {
		bun, err := filepath.EvalSymlinks(s.Bun)
		if err != nil {
			return nil, fmt.Errorf("bun: %w", err)
		}
		if script, err = filepath.EvalSymlinks(script); err != nil {
			return nil, err
		}
		name, argv := jailCommand(bwrap, bun, script, []string{scriptRoot(script)}, real, timeout, mem, args)
		cmd = exec.CommandContext(rctx, name, argv...)
		cmd.Env = []string{}
	}
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if rctx.Err() != nil {
			msg = fmt.Sprintf("the sandbox did not finish within %s", timeout+15*time.Second)
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s: %w", msg, api.ErrInvalid)
	}
	return c.Decode(plugindef.TypeOf(t, outType), stdout.Bytes())
}

// Evaluate evaluates the definition of the plugin in dir, whose manifest
// is m, and checks it against the manifest.
func (s Sandbox) Evaluate(ctx context.Context, dir string, m *plugindef.Manifest) (*plugindef.Definition, error) {
	out, err := s.call(ctx, "evaluate", "Evaluate", map[string]any{"plugin": m.ID, "version": m.Version, "dir": dir, "entry": m.Entry.Definition}, "PluginDefinition")
	if err != nil {
		return nil, fmt.Errorf("plugin %s: %s: %w", m.ID, m.Entry.Definition, err)
	}
	t, c := plugindef.SandboxTypes()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// A root refuses a link that leaves the folder.
	if out, err = plugindef.ReadInterfaces(t, out, root.FS()); err != nil {
		return nil, fmt.Errorf("plugin %s: %v: %w", m.ID, err, api.ErrInvalid)
	}
	b, err := c.Encode(plugindef.TypeOf(t, "PluginDefinition"), out)
	if err != nil {
		return nil, err
	}
	d, err := plugindef.DecodeDefinition(b)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: %w", m.ID, err)
	}
	if err := m.CheckDefinition(d); err != nil {
		return nil, err
	}
	return d, nil
}

// Migrate calls the migrate of the plugin in dir on a feature's config
// value, written for version from.
func (s Sandbox) Migrate(ctx context.Context, dir string, m *plugindef.Manifest, feature, from string, config map[string]any) (map[string]any, error) {
	t, _ := plugindef.SandboxTypes()
	out, err := s.call(ctx, "migrate", "Migrate", map[string]any{"dir": dir, "entry": m.Entry.Definition, "feature": feature,
		"from": from, "config": sval.ValuesOut(t, config)}, "ValueMap")
	if err != nil {
		return nil, fmt.Errorf("plugin %s: migrate %s: %w", m.ID, feature, err)
	}
	return sval.ValuesIn(t, out)
}

// Read reads the plugin in dir: its manifest, and its definition as the
// sandbox evaluates it.
func (s Sandbox) Read(ctx context.Context, dir string) (*plugindef.Manifest, *plugindef.Definition, error) {
	m, err := plugindef.ReadManifest(dir)
	if err != nil {
		return nil, nil, err
	}
	d, err := s.Evaluate(ctx, dir, m)
	if err != nil {
		return nil, nil, err
	}
	return m, d, nil
}

var unjailedOnce sync.Once

// scriptRoot is what the jail shows of the sandbox's script: its folder,
// or, for a script in a checkout, the workspace around it, which holds the
// packages it imports.
func scriptRoot(script string) string {
	d := filepath.Dir(script)
	for p := d; p != filepath.Dir(p); p = filepath.Dir(p) {
		if _, err := os.Stat(filepath.Join(p, "bun.lock")); err == nil {
			return p
		}
	}
	return d
}

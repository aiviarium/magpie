package exthost

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
)

// bundle is the host built by `bun run build` in host/ (make host-bundle);
// CI checks that it matches the sources.
//
//go:embed bundle
var bundle embed.FS

// BunPaths are where Bun is looked for, after $ROOKERY_BUN and before
// $PATH: a server install puts it beside rookery.
var BunPaths = []string{"/usr/lib/rookery/bun", "/usr/local/lib/rookery/bun"}

// FindBun returns the bun to run the host with.
func FindBun() (string, error) {
	if p := os.Getenv("ROOKERY_BUN"); p != "" {
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			return "", fmt.Errorf("exthost: ROOKERY_BUN is %s, which is no bun", p)
		}
		return p, nil
	}
	for _, p := range BunPaths {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	p, err := exec.LookPath("bun")
	if err != nil {
		return "", errors.New("exthost: Bun is not installed; rookery server install puts it at /usr/lib/rookery/bun, or set ROOKERY_BUN")
	}
	return p, nil
}

// BundleHash names the embedded bundle's contents.
func BundleHash() string {
	h := sha256.New()
	names := bundleFiles()
	for _, n := range names {
		b, _ := bundle.ReadFile("bundle/" + n)
		fmt.Fprintf(h, "%s %d\n", n, len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func bundleFiles() []string {
	var names []string
	_ = fs.WalkDir(bundle, "bundle", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel("bundle", p)
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(names)
	return names
}

// Extract writes the embedded bundle under dir, in a directory named by
// its hash, and returns that directory's main.js. A bundle already there
// is kept.
func Extract(dir string) (string, error) {
	out := filepath.Join(dir, "host-"+BundleHash())
	main := filepath.Join(out, "main.js")
	if _, err := os.Stat(filepath.Join(out, ".complete")); err == nil {
		return main, nil
	}
	tmp, err := os.MkdirTemp(dir, ".host-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	for _, n := range bundleFiles() {
		b, err := bundle.ReadFile("bundle/" + n)
		if err != nil {
			return "", err
		}
		p := filepath.Join(tmp, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return "", err
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, ".complete"), nil, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, out); err != nil {
		if _, serr := os.Stat(filepath.Join(out, ".complete")); serr == nil {
			return main, nil // another process extracted it first
		}
		return "", err
	}
	return main, nil
}

// BundleCommand runs the embedded bundle, extracted under dir, with bun.
func BundleCommand(bun, dir string) func(context.Context) (*exec.Cmd, error) {
	return func(ctx context.Context) (*exec.Cmd, error) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		main, err := Extract(dir)
		if err != nil {
			return nil, fmt.Errorf("exthost: extract the host: %w", err)
		}
		return hostCmd(bun, main), nil
	}
}

// SourceCommand runs the host from its sources (host/src/main.ts of a
// checkout), for tests and development.
func SourceCommand(bun, main string) func(context.Context) (*exec.Cmd, error) {
	return func(context.Context) (*exec.Cmd, error) { return hostCmd(bun, main), nil }
}

func hostCmd(bun, main string) *exec.Cmd {
	// Not CommandContext: Host ends the process itself, after GoAway and
	// a grace period.
	cmd := exec.Command(bun, "run", "--no-install", main)
	cmd.Dir = filepath.Dir(main)
	// The server's own environment (its database URL among it) is not the
	// plugins' business.
	cmd.Env = []string{"NO_COLOR=1", "PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.TempDir()}
	return cmd
}

// CheckCheckout reports whether a source checkout at repo has the
// TypeScript packages that plugins written in it import (@rookery/sdk
// and what it needs), which `bun install` puts in node_modules. Tests
// that run plugins from the checkout skip without them, rather than wait
// for a host that cannot load them.
func CheckCheckout(repo string) error {
	for _, p := range []string{"@rookery/sdk/package.json", "yjs/package.json"} {
		if _, err := os.Stat(filepath.Join(repo, "node_modules", p)); err != nil {
			return fmt.Errorf("exthost: %s has no node_modules/%s; run `bun install` there (make bun-deps)", repo, filepath.Dir(p))
		}
	}
	return nil
}

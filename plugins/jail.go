package plugins

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aiviarium/rookery/platform/api"
)

const jailHelp = "install bubblewrap (apt install bubblewrap); on Ubuntu 24.04 and later its AppArmor profile, from the apparmor package, allows it to make user namespaces"

var (
	bwrapOnce sync.Once
	bwrapPath string
	bwrapErr  error
)

// JailTool finds bubblewrap and checks that it can make an unprivileged
// jail with its own mount, PID and network namespaces. The answer is
// kept for the life of the process.
func JailTool() (string, error) {
	bwrapOnce.Do(func() {
		p, err := exec.LookPath("bwrap")
		if err != nil {
			bwrapErr = fmt.Errorf("bwrap is not installed: %s", jailHelp)
			return
		}
		args := append(jailBase(), "--ro-bind", "/", "/", "--", "/bin/true")
		if _, err := exec.Command(p, args...).CombinedOutput(); err != nil {
			args = append(jailBase(), "--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--", "/usr/bin/true")
			if out, err2 := exec.Command(p, args...).CombinedOutput(); err2 != nil {
				bwrapErr = fmt.Errorf("bwrap cannot make a jail here (%v: %s): %s", err2, trim(out), jailHelp)
				return
			}
		}
		bwrapPath = p
	})
	return bwrapPath, bwrapErr
}

func trim(b []byte) string {
	if len(b) > 300 {
		b = b[:300]
	}
	return string(b)
}

func jailBase() []string {
	return []string{"--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--unshare-cgroup-try",
		"--die-with-parent", "--new-session", "--clearenv"}
}

// jailCommand wraps a run of bun in bubblewrap: a fresh user, mount, PID,
// IPC, UTS and network namespace, no capabilities, a read-only root made
// only of Bun, the sandbox's own files, the system libraries Bun links to
// and the plugin's folder at /plugin, and a private /tmp. prlimit adds the
// kernel's own caps on CPU time, file size and open files.
func jailCommand(bwrap, bun, script string, roots []string, pluginDir string, timeout time.Duration, memMB int, args []string) (string, []string) {
	argv := jailBase()
	argv = append(argv, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--setenv", "HOME", "/tmp", "--setenv", "TMPDIR", "/tmp", "--setenv", "NO_COLOR", "1")
	for _, l := range []string{"/lib", "/lib64", "/usr/lib", "/usr/lib64"} {
		if target, err := os.Readlink(l); err == nil {
			argv = append(argv, "--symlink", target, l)
		} else if _, err := os.Stat(l); err == nil {
			argv = append(argv, "--ro-bind", l, l)
		}
	}
	seen := map[string]bool{}
	for _, r := range append([]string{bun}, roots...) {
		if !seen[r] {
			seen[r] = true
			argv = append(argv, "--ro-bind", r, r)
		}
	}
	argv = append(argv, "--ro-bind", pluginDir, JailPluginDir, "--remount-ro", "/", "--chdir", filepath.Dir(script), "--", bun, "run", "--no-install", script)
	argv = append(argv, args...)
	// Bun maps address space far beyond what it uses, so RLIMIT_AS would
	// have to be so high that it caps nothing; CPU time, file size and
	// descriptors are limited here, and the worker caps resident memory.
	cpu := int(timeout.Seconds()) + 20
	pl := []string{"--cpu=" + strconv.Itoa(cpu), "--fsize=" + strconv.Itoa(16<<20), "--nofile=256", "--core=0", "--", bwrap}
	if p, err := exec.LookPath("prlimit"); err == nil {
		return p, append(pl, argv...)
	}
	return bwrap, argv
}

// JailPluginDir is where the plugin's folder is in the jail.
const JailPluginDir = "/plugin"

// checkTree refuses a folder with a link that leaves it, before anything
// bundles it. The worker checks every file it loads again.
func checkTree(dir string) error {
	var bad error
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			bad = fmt.Errorf("%s is a link that leads nowhere: %w", rel(dir, p), api.ErrInvalid)
			return filepath.SkipAll
		}
		if !within(dir, r) {
			bad = fmt.Errorf("%s is a link that leads outside the plugin's folder: %w", rel(dir, p), api.ErrInvalid)
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return err
	}
	return bad
}

func rel(dir, p string) string {
	if r, err := filepath.Rel(dir, p); err == nil {
		return r
	}
	return p
}

func within(dir, p string) bool {
	r, err := filepath.Rel(dir, p)
	return err == nil && r != ".." && !strings.HasPrefix(r, "../") && !filepath.IsAbs(r)
}

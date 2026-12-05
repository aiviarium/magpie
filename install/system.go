package install

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// CommandTimeout bounds one command; every wait in the install is at most
// two minutes and fails with what it waited for.
const CommandTimeout = 2 * time.Minute

// System runs commands. Tests replace it.
type System interface {
	// Run runs a command with stdin and returns its standard output; the
	// error carries the end of its standard error.
	Run(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error)
}

// Exec runs commands for real.
type Exec struct{}

// Run implements System.
func (Exec) Run(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, CommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C")
	cmd.WaitDelay = 5 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return out, fmt.Errorf("%s %s did not finish within %v", name, strings.Join(args, " "), CommandTimeout)
	}
	if err != nil {
		msg := tail(stderr.Bytes())
		if msg == "" {
			msg = tail(out)
		}
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, msg)
	}
	return out, nil
}

func tail(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 800 {
		s = "…" + s[len(s)-800:]
	}
	return s
}

func (i *Installer) run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := i.sys.Run(ctx, nil, name, args...)
	return strings.TrimSpace(string(out)), err
}

func (i *Installer) runIn(ctx context.Context, stdin []byte, name string, args ...string) (string, error) {
	out, err := i.sys.Run(ctx, bytes.NewReader(stdin), name, args...)
	return strings.TrimSpace(string(out)), err
}

// file is one file copied into a container.
type file struct {
	name     string
	data     []byte
	mode     int64
	uid, gid int
}

// copyIn copies files into a container's directory with their owners and
// modes, through a tar stream on stdin (docker cp -a), so no secret is on
// a command line or in a bind mount.
func (i *Installer) copyIn(ctx context.Context, container, dir string, files ...file) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), Uid: f.uid, Gid: f.gid, ModTime: time.Now(), Typeflag: tar.TypeReg}
		if strings.HasSuffix(f.name, "/") {
			h.Typeflag, h.Size = tar.TypeDir, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := tw.Write(f.data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	_, err := i.runIn(ctx, buf.Bytes(), "docker", "cp", "-a", "-", container+":"+dir)
	return err
}

// poll calls cond every interval until it returns nil or limit passes;
// the error says what was waited for and the last failure.
func poll(ctx context.Context, what string, limit, interval time.Duration, cond func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var last error
	for {
		if last = cond(ctx); last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: not within %v (%v)", what, limit, last)
		case <-time.After(interval):
		}
	}
}

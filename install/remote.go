package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aiviarium/magpie/release"
)

// RemoteDir is where the files of an install over SSH go on the server.
const RemoteDir = "/root/.magpie-install"

// RemoteOptions configure an install over SSH: the program is fetched from
// a release here, checked, and copied to the server, which then runs the
// same install as from its own shell.
type RemoteOptions struct {
	// Target is USER@HOST, and the user must be root.
	Target     string
	SSHKey     string
	SSHOptions []string
	// Binary is a local program to copy instead of fetching the release's.
	Binary string
	// Answers are passed on; files they name are copied too.
	Answers Answers
	// Yes takes the defaults and asks nothing.
	Yes bool
	// Plan prints the steps and changes nothing, on this machine or the server.
	Plan bool
	Out  io.Writer
	// Version is this program's, which picks its release when it names one.
	Version string
	// Source is where releases come from (default: GitHub).
	Source *release.Source
	// SSH, if set, replaces running ssh (tests).
	SSH func(ctx context.Context, stdin io.Reader, out io.Writer, args ...string) ([]byte, error)
}

// SSH timeouts: one command, and the install itself.
const (
	sshTimeout     = 2 * time.Minute
	installTimeout = 10 * time.Minute
)

func (o *RemoteOptions) ssh(ctx context.Context, timeout time.Duration, stdin io.Reader, out io.Writer, cmd string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := []string{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=15",
		"-o", "ServerAliveInterval=15", "-o", "ControlMaster=no", "-o", "ControlPath=none"}
	if o.SSHKey != "" {
		args = append(args, "-i", o.SSHKey)
	}
	for _, s := range o.SSHOptions {
		args = append(args, "-o", s)
	}
	args = append(args, o.Target, "--", cmd)
	if o.SSH != nil {
		return o.SSH(ctx, stdin, out, args...)
	}
	c := exec.CommandContext(ctx, "ssh", args...)
	c.Stdin = stdin
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	if out != nil {
		c.Stdout = io.MultiWriter(&stdout, out)
	}
	c.Stderr = &stderr
	if out != nil {
		c.Stderr = io.MultiWriter(&stderr, out)
	}
	c.WaitDelay = 5 * time.Second
	err := c.Run()
	if ctx.Err() != nil {
		return stdout.Bytes(), fmt.Errorf("ssh %s %q did not finish within %v", o.Target, cmd, timeout)
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if out != nil {
			msg = "see above"
		}
		return stdout.Bytes(), fmt.Errorf("ssh %s %q: %w (%s)", o.Target, cmd, err, msg)
	}
	return stdout.Bytes(), nil
}

// upload copies a local file to path on the server unless it is there
// already, and says whether it copied it.
func (o *RemoteOptions) upload(ctx context.Context, local, path string, mode os.FileMode) (bool, error) {
	f, err := os.Open(local)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	cur, _ := o.ssh(ctx, sshTimeout, nil, nil, "sha256sum "+shellQuote(path)+" 2>/dev/null || true")
	if strings.HasPrefix(string(cur), sum+" ") {
		return false, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	q, qn := shellQuote(path), shellQuote(path+".new")
	cmd := fmt.Sprintf("mkdir -p %s && cat > %s && chmod %o %s && mv %s %s", shellQuote(filepath.Dir(path)), qn, mode, qn, qn, q)
	if _, err := o.ssh(ctx, installTimeout, f, nil, cmd); err != nil {
		return false, err
	}
	return true, nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (o *RemoteOptions) source() release.Source {
	if o.Source != nil {
		return *o.Source
	}
	return release.Source{}
}

// remotePlan is the plan's version of InstallRemote: the same steps, without
// downloading, copying or running anything on the server.
func (o *RemoteOptions) plan(ctx context.Context, osName, arch, tag, name string) error {
	fmt.Fprintf(o.Out, "\n  %-28s %s\n", "release", tag+" "+name+", checked against its signed SHA256SUMS")
	fmt.Fprintf(o.Out, "  %-28s %s\n", "copy", RemoteDir+"/magpie, over SSH (nothing is copied with --plan)")
	fmt.Fprintf(o.Out, "  %-28s magpie server install, over SSH (nothing runs with --plan)\n\n", "install")
	return Run(ctx, Options{Answers: o.Answers, Plan: true, Out: o.Out, Version: o.Version})
}

// InstallRemote installs Magpie on the server over SSH: it reads the
// server's system and architecture, fetches that release's program, checks
// it against the release's SHA256SUMS and their signature, copies it, and
// runs the install there, streaming its output.
func InstallRemote(ctx context.Context, o RemoteOptions) error {
	if o.Out == nil {
		o.Out = io.Discard
	}
	if u, h, ok := strings.Cut(o.Target, "@"); !ok || u == "" || h == "" {
		return usageErr("server install: give the server as USER@ADDRESS, such as root@203.0.113.7")
	}
	if o.Plan {
		fmt.Fprintf(o.Out, "Installing Magpie %s on %s over SSH would:\n", o.Version, o.Target)
	} else {
		fmt.Fprintf(o.Out, "Installing Magpie %s on %s over SSH.\n", o.Version, o.Target)
	}
	start := time.Now()
	step := func(what string) func(string) {
		t := time.Now()
		fmt.Fprintf(o.Out, "  %-28s ", what)
		return func(detail string) { fmt.Fprintf(o.Out, "%s (%v)\n", detail, time.Since(t).Round(time.Millisecond)) }
	}

	done := step("ssh")
	out, err := o.ssh(ctx, sshTimeout, nil, nil, "id -u; uname -s; uname -m")
	if err != nil {
		return fmt.Errorf("%w; the install needs root on the server (ssh root@ADDRESS, with your key in its authorized_keys)", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 3 {
		return fmt.Errorf("the server answered %q, not its user, system and architecture", strings.TrimSpace(string(out)))
	}
	if lines[0] != "0" {
		return fmt.Errorf("%s is not root; the install needs root on the server", o.Target)
	}
	osName, arch, err := systemOf(lines[1], lines[2])
	if err != nil {
		return err
	}
	done("reached as root (" + osName + "/" + arch + ")")

	done = step("release")
	tag := o.Version
	if release.ValidTag(tag) {
		tag = "v" + strings.TrimPrefix(tag, "v")
	} else {
		if tag, _, err = o.source().Latest(ctx); err != nil {
			return fmt.Errorf("the newest release: %w", err)
		}
	}
	name := "magpie-" + osName + "-" + arch
	if o.Plan {
		done(tag + " " + name + ", would be checked")
		return o.plan(ctx, osName, arch, tag, name)
	}
	var local, dir string
	if o.Binary != "" {
		local = o.Binary
		done("the given " + filepath.Base(local))
	} else {
		sums, err := o.source().Sums(ctx, tag)
		if err != nil {
			return err
		}
		sum, ok := sums[name]
		if !ok {
			return fmt.Errorf("magpie %s has no %s", tag, name)
		}
		if dir, err = os.MkdirTemp("", "magpie-install-"); err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if local, err = o.source().Download(ctx, tag, name, dir, sum); err != nil {
			return err
		}
		done(tag + " " + name + ", checked")
	}

	done = step("copy")
	changed, err := o.upload(ctx, local, RemoteDir+"/magpie", 0o755)
	if err != nil {
		return err
	}
	done(map[bool]string{true: "copied", false: "up to date"}[changed])

	done = step("install")
	args, err := o.installArgs(ctx, true)
	if err != nil {
		return err
	}
	var q []string
	for _, s := range args {
		q = append(q, shellQuote(s))
	}
	fmt.Fprintln(o.Out)
	_, installErr := o.ssh(ctx, installTimeout, nil, indent(o.Out), strings.Join(q, " ")+" 2>&1")
	if o.Answers.HubAdminTokenFile != "" {
		if _, err := o.ssh(ctx, sshTimeout, nil, nil, "rm -f "+shellQuote(RemoteDir+"/hub-admin-token")); err != nil {
			fmt.Fprintf(o.Out, "Could not remove the hub admin token from %s: %v\n", o.Target, err)
		}
	}
	if installErr != nil {
		return fmt.Errorf("the install on the server failed: %w", installErr)
	}
	done("installed on the server")
	fmt.Fprintf(o.Out, "Magpie is installed on %s (%v).\n", o.Target, time.Since(start).Round(time.Second))
	return nil
}

// installArgs are the flags of the install on the server; files the answers
// name are copied first, and the server is given their paths there.
func (o *RemoteOptions) installArgs(ctx context.Context, remote bool) ([]string, error) {
	a := o.Answers
	place := func(local, name string, mode os.FileMode) (string, error) {
		if !remote {
			return local, nil
		}
		path := RemoteDir + "/" + name
		if _, err := o.upload(ctx, local, path, mode); err != nil {
			return "", err
		}
		return path, nil
	}
	args := []string{RemoteDir + "/magpie", "server", "install"}
	if o.Yes {
		args = append(args, "--yes")
	}
	for _, f := range []struct {
		flag, local, name string
		mode              os.FileMode
	}{
		{"--hub-admin-token-file", a.HubAdminTokenFile, "hub-admin-token", 0o600},
		{"--database-url-file", a.DatabaseURLFile, "database-url", 0o600},
		{"--tls-cert", a.TLSCert, "tls-cert", 0o644},
		{"--tls-key", a.TLSKey, "tls-key", 0o600},
	} {
		if f.local == "" {
			continue
		}
		path, err := place(f.local, f.name, f.mode)
		if err != nil {
			return nil, err
		}
		args = append(args, f.flag, path)
	}
	for _, f := range []struct{ flag, v string }{
		{"--hub", a.Hub}, {"--issuer-id", a.IssuerID}, {"--host", a.Host},
		{"--oidc-issuer", a.OIDCIssuer}, {"--sparrow-url", a.SparrowURL},
	} {
		if f.v != "" {
			args = append(args, f.flag, f.v)
		}
	}
	for _, f := range []struct {
		flag string
		v    int
	}{{"--postgres-port", a.PostgresPort}, {"--hub-port", a.HubPort}, {"--sign-in-port", a.SignInPort}} {
		if f.v != 0 {
			args = append(args, f.flag, fmt.Sprint(f.v))
		}
	}
	for _, f := range []struct {
		flag string
		on   bool
	}{{"--no-live-documents", a.NoLiveDocuments}, {"--own-hub", a.OwnHub}, {"--sign-in", a.SignIn}, {"--no-sign-in", a.NoSignIn}} {
		if f.on {
			args = append(args, f.flag)
		}
	}
	for _, f := range []struct {
		flag string
		vs   []string
	}{{"--redirect", a.Redirects}, {"--admin-group", a.AdminGroups}, {"--member-group", a.MemberGroups}} {
		for _, v := range f.vs {
			args = append(args, f.flag, v)
		}
	}
	return args, nil
}

// systemOf maps uname's answers to the release's names.
func systemOf(system, machine string) (osName, arch string, err error) {
	osName = strings.ToLower(strings.TrimSpace(system))
	if osName != "linux" {
		return "", "", fmt.Errorf("magpie installs on Linux; the server is %s", strings.TrimSpace(system))
	}
	switch strings.TrimSpace(machine) {
	case "x86_64", "amd64":
		return "linux", "amd64", nil
	case "aarch64", "arm64":
		return "linux", "arm64", nil
	}
	return "", "", fmt.Errorf("magpie has no release for %s", strings.TrimSpace(machine))
}

type usageErrorT struct{ error }

// usageErr is a mistake on the command line.
func usageErr(f string, a ...any) error { return usageErrorT{fmt.Errorf(f, a...)} }

// IsUsage reports whether err is a mistake on the command line.
func IsUsage(err error) bool {
	var u usageErrorT
	return errors.As(err, &u)
}

// indent prefixes the server's lines.
func indent(w io.Writer) io.Writer { return &prefixer{w: w, start: true} }

type prefixer struct {
	w     io.Writer
	start bool
}

func (p *prefixer) Write(b []byte) (int, error) {
	var out []byte
	for _, c := range b {
		if p.start {
			out = append(out, "  | "...)
			p.start = false
		}
		out = append(out, c)
		if c == '\n' {
			p.start = true
		}
	}
	if _, err := p.w.Write(out); err != nil {
		return 0, err
	}
	return len(b), nil
}

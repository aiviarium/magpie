// Package cli is the `magpie` command line: the server and, later, its
// installer and the commands that manage it. Output is for people by
// default and JSON with --json; errors say what failed and what to try.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// Env is where a command runs.
type Env struct {
	Stdout, Stderr io.Writer
	// Version and Commit are the program's, set at link time.
	Version, Commit string
}

type command struct {
	name, args, summary string
	run                 func(ctx context.Context, e *Env, args []string) error
}

func commands() []command {
	return []command{
		{"serve", "[--config FILE] [--socket PATH]", "run Magpie: node magpie of its hub, and the local socket", runServe},
		{"account invite", "--local [--admin] [--name NAME] [--email ADDRESS] [--hours N]", "invite a person to Magpie's own sign-in", runAccountInvite},
		{"server install", "[USER@ADDRESS] --hub LINK [--sign-in --host NAME] | --own-hub --host NAME [FLAGS]", "install Magpie on this server or, over SSH, another one, joining a hub or with a hub of its own (--plan prints what would be done)", runServerInstall},
		{"server status", "[--json] [--socket PATH]", "how magpie serve is: its version, the store's schema and its link to the hub", runServerStatus},
		{"server check-release", "[--local]", "look for a newer release now, and show the server's version and last upgrade", runServerCheckRelease},
		{"server set-auto-upgrade", "on|off [--local]", "let the server upgrade itself to newer releases, or not", runServerSetAutoUpgrade},
		{"server upgrade", "[--version V] [--force] [--local]", "upgrade the server to a release, rolling back if it does not come up", runServerUpgrade},
		{"server upgrade-apply", "", "the upgrade unit's: upgrade as root as magpie serve asked", runServerUpgradeApply},
		{"server refresh", "", "bring the units and Bun in step with this program (the upgrade runs it)", runServerRefresh},
		{"server backup", "[--out PATH]", "write a backup of the database, every blob and the sealing key", runServerBackup},
		{"server restore", "PATH [--force]", "put a backup back, with the server stopped and started around it", runServerRestore},
		{"login", "[--hub URL --pin PIN [--sign-in-ca-pin PIN]] [--device]", "sign in to the hub for the server commands", runLogin},
		{"logout", "", "forget the hub's sign-in", runLogout},
		{"version", "[--json]", "print the version, or with --json the release manifest (release.json)", runVersion},
		{"help", "[COMMAND] [--markdown]", "explain a command, or list them all", runHelp},
	}
}

// errUsage fails a command whose arguments are wrong, after its usage was
// printed.
var errUsage = errors.New("usage")

// Run runs the command args name and returns the process's exit code: 0,
// 1 when the command failed, 2 for a usage error.
func Run(ctx context.Context, e *Env, args []string) int {
	if e.Stdout == nil {
		e.Stdout = os.Stdout
	}
	if e.Stderr == nil {
		e.Stderr = os.Stderr
	}
	if len(args) == 0 {
		usage(e.Stderr)
		return 2
	}
	switch args[0] {
	case "--version", "-version":
		fmt.Fprintln(e.Stdout, "magpie", e.Version)
		return 0
	case "-h", "--help", "-help":
		usage(e.Stdout)
		return 0
	}
	c, rest, ok := find(args)
	if !ok {
		fmt.Fprintf(e.Stderr, "magpie: there is no command %q\n\n", strings.Join(args, " "))
		usage(e.Stderr)
		return 2
	}
	err := c.run(ctx, e, rest)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage), errors.Is(err, flag.ErrHelp):
		return 2
	}
	fmt.Fprintln(e.Stderr, "magpie:", err)
	return 1
}

// find picks the command of the longest name the arguments start with.
func find(args []string) (command, []string, bool) {
	var best command
	n := 0
	for _, c := range commands() {
		words := strings.Fields(c.name)
		if len(words) > len(args) || len(words) <= n {
			continue
		}
		match := true
		for i, w := range words {
			if args[i] != w {
				match = false
				break
			}
		}
		if match {
			best, n = c, len(words)
		}
	}
	return best, args[n:], n > 0
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "Usage: magpie COMMAND [ARGS]")
	fmt.Fprintln(w)
	for _, c := range commands() {
		fmt.Fprintf(w, "  %-28s %s\n", strings.TrimSpace(c.name+" "+c.args), c.summary)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Run magpie help COMMAND for a command's flags.")
}

// flags is a command's flag set, which prints its usage to stderr.
func flags(e *Env, name string) *flag.FlagSet {
	fs := flag.NewFlagSet("magpie "+name, flag.ContinueOnError)
	fs.SetOutput(e.Stderr)
	if captured != nil {
		captured(fs)
	}
	return fs
}

// parse parses a command's flags, and refuses arguments left over.
func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "%s: unexpected %q\n", fs.Name(), fs.Arg(0))
		return errUsage
	}
	return nil
}

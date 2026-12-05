package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
)

func runHelp(ctx context.Context, e *Env, args []string) error {
	markdown := false
	var words []string
	for _, a := range args {
		if a == "--markdown" {
			markdown = true
			continue
		}
		words = append(words, a)
	}
	if markdown {
		return reference(e)
	}
	if len(words) == 0 {
		usage(e.Stdout)
		return nil
	}
	c, rest, ok := find(words)
	if !ok || len(rest) > 0 {
		return fmt.Errorf("there is no command %q: run magpie help for the list", strings.Join(words, " "))
	}
	fmt.Fprintf(e.Stdout, "Usage: magpie %s\n\n%s.\n", strings.TrimSpace(c.name+" "+c.args), capitalize(c.summary))
	if fs := flagsOf(c); fs != nil {
		fmt.Fprintln(e.Stdout)
		fs.SetOutput(e.Stdout)
		fs.PrintDefaults()
	}
	return nil
}

// reference writes every command, with its flags, as Markdown.
func reference(e *Env) error {
	fmt.Fprintln(e.Stdout, "# magpie")
	fmt.Fprintln(e.Stdout)
	fmt.Fprintln(e.Stdout, "The commands of `magpie`, from `magpie help --markdown`.")
	for _, c := range commands() {
		fmt.Fprintf(e.Stdout, "\n## magpie %s\n\n```\nmagpie %s\n```\n\n%s.\n", c.name, strings.TrimSpace(c.name+" "+c.args), capitalize(c.summary))
		if fs := flagsOf(c); fs != nil {
			fmt.Fprintln(e.Stdout)
			fs.VisitAll(func(f *flag.Flag) { fmt.Fprintf(e.Stdout, "- `--%s`: %s\n", f.Name, f.Usage) })
		}
	}
	return nil
}

// flagsOf is a command's flag set, found by running it with -h into a
// discarded output; nil for one without flags.
func flagsOf(c command) *flag.FlagSet {
	var got *flag.FlagSet
	e := &Env{Stdout: io.Discard, Stderr: io.Discard}
	captured = func(fs *flag.FlagSet) { got = fs }
	defer func() { captured = nil }()
	_ = c.run(context.Background(), e, []string{"-h"})
	if got == nil {
		return nil
	}
	n := 0
	got.VisitAll(func(*flag.Flag) { n++ })
	if n == 0 {
		return nil
	}
	return got
}

// captured, while help reads a command's flags, is given each flag set a
// command makes.
var captured func(*flag.FlagSet)

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

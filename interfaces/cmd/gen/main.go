// Command gen writes the files generated from the interface definitions:
// vectors/ (canonical encodings, hashes and test vectors) and docs/ (the
// reference). Run it in interfaces/:
//
//	go run ./cmd/gen
//
// It refuses a change that breaks an interface already in vectors/, as
// core 6.7 counts breaking, unless -allow-breaking is given. Breaking
// changes need a new major version once an interface is published.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/aiviarium/rookery/interfaces/internal/gen"
)

func main() {
	root := flag.String("dir", ".", "the interfaces module's directory")
	allow := flag.Bool("allow-breaking", false, "write even when a change breaks an interface in vectors/")
	check := flag.Bool("check", false, "only report stale files, and fail if there are any")
	flag.Parse()
	if err := run(*root, *allow, *check); err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
}

func run(root string, allow, check bool) error {
	want, err := gen.Files()
	if err != nil {
		return err
	}
	have, err := gen.Read(root)
	if err != nil {
		return err
	}
	if err := gen.WithPrevious(want, have); err != nil {
		return err
	}
	stale := gen.Stale(want, have)
	if check {
		for _, p := range stale {
			fmt.Println(p)
		}
		if len(stale) > 0 {
			return fmt.Errorf("%d files are stale", len(stale))
		}
		return nil
	}
	if err := gen.Compatible(have); err != nil {
		if !allow {
			return fmt.Errorf("%v\n(use -allow-breaking while the interfaces are unpublished, or give the interface a new major version)", err)
		}
		fmt.Fprintln(os.Stderr, "gen: writing despite", err)
	}
	if err := gen.Write(root, want, have); err != nil {
		return err
	}
	fmt.Printf("%d files, %d changed\n", len(want), len(stale))
	return nil
}

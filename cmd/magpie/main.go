// Command magpie is Magpie's server and command line (package cli).
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/aiviarium/magpie/cli"
)

// version and commit are set at link time with -X main.version=… and
// -X main.commit=….
var (
	version = "dev"
	commit  string
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, &cli.Env{Version: version, Commit: commit}, os.Args[1:])
	stop()
	os.Exit(code)
}

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/install"
)

func runAccountInvite(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "account invite")
	local := fs.Bool("local", false, "make the invite over the local socket, as root or the magpie account on the server")
	socket := fs.String("socket", config.SocketPath, "the local socket")
	admin := fs.Bool("admin", false, "invite an administrator; otherwise a member")
	name := fs.String("name", "", "the person's name, which they may change when they use the link")
	email := fs.String("email", "", "their e-mail address")
	hours := fs.Uint64("hours", 0, "how long the link lasts (default 7 days)")
	asJSON := fs.Bool("json", false, "print the invite as JSON")
	if err := parse(fs, args); err != nil {
		return err
	}
	if !*local {
		return errors.New("account invite works over the local socket for now: run it on the server with --local")
	}
	link, exp, err := install.Invite(ctx, *socket, *admin, *name, *email, *hours)
	if err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{"link": link, "expiresAt": exp}, "", "  ")
		fmt.Fprintln(e.Stdout, string(b))
		return nil
	}
	fmt.Fprintf(e.Stdout, "%s\n\nThe link makes the account once, until %s.\n", link, exp.Local().Format("2 Jan 2006 15:04"))
	return nil
}

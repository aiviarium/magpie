package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aiviarium/sparrow/go/node"
	"github.com/aiviarium/sparrow/go/transport/pipe"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/interfaces/conform/sval"
)

func runAccountInvite(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "account invite")
	local := fs.Bool("local", false, "make the invite over the local socket, as root or the magpie account on the server")
	socket := fs.String("socket", config.SocketPath, "the local socket")
	admin := fs.Bool("admin", false, "invite an administrator; otherwise a member")
	name := fs.String("name", "", "the person's name, which they may change when they use the link")
	email := fs.String("email", "", "their e-mail address")
	hours := fs.Uint("hours", 0, "how long the link lasts (default 7 days)")
	asJSON := fs.Bool("json", false, "print the invite as JSON")
	if err := parse(fs, args); err != nil {
		return err
	}
	if !*local {
		return errors.New("account invite works over the local socket for now: run it on the server with --local")
	}
	in := map[string]any{"admin": *admin}
	if *name != "" {
		in["name"] = *name
	}
	if *email != "" {
		in["email"] = *email
	}
	if *hours > 0 {
		in["hours"] = uint64(*hours)
	}
	out, err := callLocal(ctx, *socket, "Local.invite", "LocalInvite", in, "LocalInvited")
	if err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{"link": out["link"], "expiresAt": out["expiresAt"]}, "", "  ")
		fmt.Fprintln(e.Stdout, string(b))
		return nil
	}
	exp, _ := out["expiresAt"].(time.Time)
	fmt.Fprintf(e.Stdout, "%s\n\nThe link makes the account once, until %s.\n", out["link"], exp.Local().Format("2 Jan 2006 15:04"))
	return nil
}

// callLocal calls a method of magpie.local on the local socket.
func callLocal(ctx context.Context, socket, method, inType string, in map[string]any, outType string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := pipe.DialUnix(ctx, socket, nil)
	if err != nil {
		return nil, fmt.Errorf("cannot reach magpie serve on %s (is it running, and are you root or the magpie account?): %w", socket, err)
	}
	n := node.New(node.Options{})
	if err := n.Connect(ctx, conn, false); err != nil {
		return nil, err
	}
	defer n.Close()
	t := sval.New(n.Session().PeerFacet("magpie.local"))
	arg, err := t.Struct(inType, in)
	if err != nil {
		return nil, err
	}
	res, err := n.Call(ctx, "magpie.local", method, arg)
	if err != nil {
		return nil, err
	}
	return t.Fields(outType, res)
}

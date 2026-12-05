package cli

import (
	"context"
	"log/slog"
	"os/user"
	"strconv"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/serve"
	"github.com/aiviarium/magpie/upgrade"
)

func runServe(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "serve")
	path := fs.String("config", config.ServerFile, "the server config, server.json")
	socket := fs.String("socket", config.SocketPath, "the local socket, for root and the magpie account; empty for none")
	if err := parse(fs, args); err != nil {
		return err
	}
	c, err := config.ReadServer(*path)
	if err != nil {
		return err
	}
	var uids []uint32
	if u, err := user.Lookup(config.Account); err == nil {
		if id, err := strconv.ParseUint(u.Uid, 10, 32); err == nil {
			uids = append(uids, uint32(id))
		}
	}
	log := slog.New(slog.NewTextHandler(e.Stderr, nil))
	ch := upgrade.DefaultChannel()
	return serve.Run(ctx, serve.Options{Config: c, Version: e.Version, SocketPath: *socket, LocalUIDs: uids, Upgrade: &ch, Log: log})
}

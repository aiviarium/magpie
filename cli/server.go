package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/aiviarium/magpie/config"
	"github.com/aiviarium/magpie/install"
)

// list is a flag that may be given more than once.
type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func runServerInstall(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "server install")
	var a install.Answers
	plan := fs.Bool("plan", false, "print what would be done and change nothing")
	fs.StringVar(&a.Hub, "hub", "", "the hub to join: its sparrow://node link, with id=magpie and pin=")
	fs.StringVar(&a.HubAdminTokenFile, "hub-admin-token-file", "", "a file with a hub administrator's bearer token, used once to add slice magpie to the hub's document when it lacks it")
	fs.StringVar(&a.DatabaseURLFile, "database-url-file", "", "a file with the postgres:// URL of a database that exists, readable by the magpie account; without it Postgres runs in Docker")
	fs.IntVar(&a.PostgresPort, "postgres-port", 0, "the loopback port of that Postgres (default 5434)")
	fs.BoolVar(&a.NoLiveDocuments, "no-live-documents", false, "do not install Bun: the live methods of documents answer unavailable")
	fs.StringVar(&a.IssuerID, "issuer-id", "", "the issuer whose groups admin and member administer and use Magpie, unless --admin-group and --member-group are given")
	var admins, members list
	fs.Var(&admins, "admin-group", "a group that administers Magpie, group:NAME@ISSUER; repeatable")
	fs.Var(&members, "member-group", "a group that uses Magpie, group:NAME@ISSUER; repeatable")
	if err := parse(fs, args); err != nil {
		return err
	}
	a.AdminGroups, a.MemberGroups = admins, members
	if !*plan && os.Geteuid() != 0 {
		return errors.New("installing a server needs root: run it with sudo")
	}
	return install.Run(ctx, install.Options{Answers: a, Plan: *plan, Out: e.Stdout, Version: e.Version})
}

func runServerStatus(ctx context.Context, e *Env, args []string) error {
	fs := flags(e, "server status")
	socket := fs.String("socket", config.SocketPath, "magpie serve's local socket")
	asJSON := fs.Bool("json", false, "print the status as JSON")
	if err := parse(fs, args); err != nil {
		return err
	}
	s, err := install.Fetch(ctx, *socket)
	if err != nil {
		return err
	}
	if *asJSON {
		b, err := json.MarshalIndent(s, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(e.Stdout, string(b))
		return nil
	}
	fmt.Fprintf(e.Stdout, "version     %s\nstore       migration %d\n", s.Version, s.Migration)
	if s.Linked {
		fmt.Fprintf(e.Stdout, "hub         linked since %s, slice %s at revision %d\n", s.Since.Local().Format("2006-01-02 15:04:05"), s.Slice, s.Revision)
	} else {
		fmt.Fprintf(e.Stdout, "hub         NOT linked: %s\n", s.Problem)
	}
	fmt.Fprintf(e.Stdout, "controller  %s\n", s.Controller)
	if s.Documents != "" {
		fmt.Fprintf(e.Stdout, "documents   live documents are off: %s\n", s.Documents)
	} else {
		fmt.Fprintf(e.Stdout, "documents   live\n")
	}
	return nil
}

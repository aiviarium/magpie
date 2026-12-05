package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/aiviarium/magpie/config"
)

// Refresh brings what the install wrote outside server.json up to this
// binary's: the directories, the units and Bun. The upgrader runs it with
// the new binary before it restarts the units; it restarts nothing.
func Refresh(ctx context.Context, o Options) error {
	i := &Installer{o: o, sys: o.System, out: o.Out}
	if i.sys == nil {
		i.sys = Exec{}
	}
	if i.out == nil {
		i.out = io.Discard
	}
	i.l = DefaultLayout()
	if o.Layout != nil {
		i.l = *o.Layout
	}
	c, err := config.ReadServer(i.l.ServerFile())
	if err != nil {
		return err
	}
	// The answers the install was given, as far as the units need them.
	i.a = Answers{NoLiveDocuments: c.Documents.Bun == ""}
	if c.Database.URLFile != i.secretPath(DatabaseURLFile) {
		i.a.DatabaseURLFile = c.Database.URLFile
	}
	if _, err := os.Stat(filepath.Join(i.l.UnitDir, HubUnit)); err == nil {
		i.a.OwnHub = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	steps := []step{{"directories", "", i.directories}, {"units", "", func(ctx context.Context) (string, error) {
		_, err := i.writeUnits(ctx)
		return "written", err
	}}}
	if !i.a.NoLiveDocuments {
		steps = append(steps, step{"bun", "", i.bun})
	}
	for _, s := range steps {
		detail, err := s.do(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
		fmt.Fprintf(i.out, "%s: %s\n", s.name, detail)
	}
	return nil
}

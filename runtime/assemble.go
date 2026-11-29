package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/blobs"
	"github.com/aiviarium/rookery/platform/connections"
	"github.com/aiviarium/rookery/platform/data"
	"github.com/aiviarium/rookery/platform/documents"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/facets"
	"github.com/aiviarium/rookery/platform/hooks"
	"github.com/aiviarium/rookery/platform/plugins"
	"github.com/aiviarium/rookery/platform/rawsql"
	"github.com/aiviarium/rookery/platform/schedules"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/secrets"
	"github.com/aiviarium/rookery/platform/settings"
)

// PartsOptions configure OpenParts.
type PartsOptions struct {
	Pool     *pgxpool.Pool
	Platform api.Facilities
	Key      *seal.Key
	// Signals wakes live queries and the change feed
	// (store.Store.Signal); nil makes them poll.
	Signals data.Signals
	// DataDir is the server's data directory; blobs go in DataDir/blobs.
	DataDir string
	// HooksAddr is the /hooks listener's address; "" leaves it off.
	HooksAddr string
	Log       *slog.Logger
}

// Parts are the platform's parts beyond the facilities (phase 5b), built
// once per process and shared by every published node.
type Parts struct {
	Data        *data.Data
	SQL         *rawsql.SQL
	Entities    *entities.Entities
	Schedules   *schedules.Schedules
	Hooks       *hooks.Hooks
	Settings    *settings.Settings
	Secrets     *secrets.Secrets
	Connections *connections.Connections
	Blobs       *blobs.Blobs
	Documents   *documents.Documents
}

// OpenParts builds every part. It starts nothing; Leader is their
// background work.
func OpenParts(ctx context.Context, o PartsOptions) (*Parts, error) {
	if o.Pool == nil || o.Platform == nil || o.Key == nil {
		return nil, errors.New("runtime: the parts need a pool, the facilities and the sealing key")
	}
	if o.DataDir == "" {
		return nil, errors.New("runtime: the parts need a data directory, for blobs")
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	p := &Parts{}
	var err error
	step := func(name string, f func() error) {
		if err == nil {
			if e := f(); e != nil {
				err = fmt.Errorf("runtime: %s: %w", name, e)
			}
		}
	}
	step("data", func() (e error) {
		p.Data, e = data.New(data.Options{Pool: o.Pool, Platform: o.Platform, Signals: o.Signals, Log: log.With("part", "data")})
		return
	})
	step("raw SQL", func() (e error) {
		p.SQL, e = rawsql.New(rawsql.Options{Pool: o.Pool, Platform: o.Platform, Key: o.Key, Log: log.With("part", "sql")})
		return
	})
	// An unsealed database turns raw SQL off, not the server: Enable and
	// every new plugin pool check again, and fail with what to run.
	step("raw SQL's advisory locks", func() error {
		if e := p.SQL.SealAdvisoryLocks(ctx); e != nil {
			var f *api.FailureError
			if !errors.As(e, &f) || f.Failure.Reason != "rookery.sql.unsealed" {
				return e
			}
			log.Warn("raw SQL for plugins is off", "err", e)
		}
		return nil
	})
	step("entities", func() (e error) {
		p.Entities, e = entities.New(entities.Options{Pool: o.Pool, Platform: o.Platform, Log: log.With("part", "entities")})
		return
	})
	step("schedules", func() (e error) {
		p.Schedules, e = schedules.Open(schedules.Options{Pool: o.Pool, Platform: o.Platform, Log: log.With("part", "schedules")})
		return
	})
	// Without Deliver, a delivery enqueues the webhook's job, which the
	// plugin's host half runs.
	step("webhooks", func() (e error) {
		p.Hooks, e = hooks.Open(hooks.Options{Pool: o.Pool, Platform: o.Platform, Key: o.Key, Addr: o.HooksAddr,
			Log: log.With("part", "hooks")})
		return
	})
	step("settings", func() (e error) {
		p.Settings, e = settings.New(settings.Options{Pool: o.Pool, Key: o.Key, Log: log.With("part", "settings")})
		return
	})
	step("secrets", func() (e error) {
		p.Secrets, e = secrets.New(o.Pool, o.Key)
		return
	})
	step("connections", func() (e error) {
		p.Connections, e = connections.Open(connections.Options{Pool: o.Pool, Key: o.Key, Log: log.With("part", "connections")})
		return
	})
	step("blobs", func() (e error) {
		p.Blobs, e = blobs.Open(blobs.Options{Pool: o.Pool, Dir: filepath.Join(o.DataDir, "blobs")})
		return
	})
	step("documents", func() (e error) {
		p.Documents, e = documents.New(documents.Options{Pool: o.Pool, Platform: o.Platform, Log: log.With("part", "documents")})
		return
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// Deps fills the parts into the facets' dependencies.
func (p *Parts) Deps(d facets.Deps) facets.Deps {
	d.Data, d.SQL, d.Entities, d.Schedules = p.Data, p.SQL, p.Entities, p.Schedules
	d.Settings, d.Secrets, d.Connections, d.Blobs = p.Settings, p.Secrets, p.Connections, p.Blobs
	d.Documents = p.Documents
	return d
}

// Install are the parts a plugin's install goes through, in order: its
// collections and migrations, its Postgres role, then what its manifest
// declares. Uninstall runs them backwards.
func (p *Parts) Install() []plugins.Part {
	return []plugins.Part{
		DataPart{p.Data},
		SQLPart{p.SQL},
		DeclarePart{p.Settings},
		DeclarePart{p.Connections},
		DeclarePart{unpurged{p.Schedules}},
		DeclarePart{unpurged{p.Hooks}},
	}
}

// Leader is the parts' background work, run only on the leader.
func (p *Parts) Leader() []func(ctx context.Context) error {
	return []func(ctx context.Context) error{p.Data.Run, p.Schedules.Run, p.Hooks.Run, p.Blobs.Run}
}

// forgetter is a part whose Forget takes no purge: what it holds is the
// plugin's declarations alone.
type forgetter interface {
	Declare(ctx context.Context, plugin string, manifest []byte) error
	Forget(ctx context.Context, plugin string) error
}

type unpurged struct{ f forgetter }

func (u unpurged) Declare(ctx context.Context, plugin string, manifest []byte) error {
	return u.f.Declare(ctx, plugin, manifest)
}

func (u unpurged) Forget(ctx context.Context, plugin string, _ bool) error {
	return u.f.Forget(ctx, plugin)
}

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/blobs"
	"github.com/aiviarium/rookery/platform/connections"
	"github.com/aiviarium/rookery/platform/data"
	"github.com/aiviarium/rookery/platform/documents"
	"github.com/aiviarium/rookery/platform/entities"
	"github.com/aiviarium/rookery/platform/exthost"
	"github.com/aiviarium/rookery/platform/facets"
	"github.com/aiviarium/rookery/platform/hooks"
	"github.com/aiviarium/rookery/platform/issues"
	"github.com/aiviarium/rookery/platform/messages"
	"github.com/aiviarium/rookery/platform/plugins"
	"github.com/aiviarium/rookery/platform/rawsql"
	"github.com/aiviarium/rookery/platform/schedules"
	"github.com/aiviarium/rookery/platform/seal"
	"github.com/aiviarium/rookery/platform/settings"
	"github.com/aiviarium/rookery/platform/sources"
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
	// SettingsDefaults and SettingsFixed are the server config's values
	// of settings (settings.Options Deployment and Fixed).
	SettingsDefaults, SettingsFixed map[string]json.RawMessage
	Log                             *slog.Logger
}

// Parts are the platform's parts beyond the facilities, built
// once per process and shared by every published node.
type Parts struct {
	Data        *data.Data
	SQL         *rawsql.SQL
	Entities    *entities.Entities
	Schedules   *schedules.Schedules
	Hooks       *hooks.Hooks
	Settings    *settings.Settings
	Connections *connections.Connections
	Blobs       *blobs.Blobs
	Documents   *documents.Documents
	Issues      *issues.Issues
	Messages    *messages.Messages
	Sources     *sources.Sources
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
		// A document's text is its whole plain text, not the part of it
		// the index keeps; the documents are made after the entities.
		text := func(ctx context.Context, uri string) (string, bool, error) {
			if p.Documents == nil {
				return "", false, nil
			}
			return p.Documents.EntityText(ctx, uri)
		}
		p.Entities, e = entities.New(entities.Options{Pool: o.Pool, Platform: o.Platform, Text: text, Log: log.With("part", "entities")})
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
		p.Settings, e = settings.New(settings.Options{Pool: o.Pool, Key: o.Key, Builtin: append(slices.Clone(settings.Rookery), issues.Setting, messages.Setting),
			Deployment: o.SettingsDefaults, Fixed: o.SettingsFixed, Log: log.With("part", "settings")})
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
		p.Documents, e = documents.New(documents.Options{Pool: o.Pool, Platform: o.Platform, Entities: p.Entities,
			Log: log.With("part", "documents")})
		return
	})
	step("issues", func() (e error) {
		p.Issues, e = issues.New(issues.Options{Pool: o.Pool, Platform: o.Platform, Settings: p.Settings, Entities: p.Entities,
			Documents: p.Documents, Signals: o.Signals, Log: log.With("part", "issues")})
		return
	})
	step("messages", func() (e error) {
		p.Messages, e = messages.New(messages.Options{Pool: o.Pool, Platform: o.Platform, Settings: p.Settings, Entities: p.Entities,
			Signals: o.Signals, Log: log.With("part", "messages")})
		return
	})
	step("sources", func() (e error) {
		p.Sources, e = sources.New(sources.Options{Pool: o.Pool, Platform: o.Platform, Entities: p.Entities, Signals: o.Signals,
			Log: log.With("part", "sources")})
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
	d.Settings, d.Connections, d.Blobs = p.Settings, p.Connections, p.Blobs
	d.Documents, d.Issues, d.Messages, d.Sources = p.Documents, p.Issues, p.Messages, p.Sources
	return d
}

// Install are the parts a plugin's install goes through, in order: its
// collections (after its migrateData on an upgrade), its Postgres role,
// its webhooks, settings and types of connection, then its schedules.
// Uninstall runs them backwards.
func (p *Parts) Install() []plugins.Part {
	return []plugins.Part{DataPart{p.Data}, SQLPart{p.SQL}, HooksPart{p.Hooks}, SettingsPart{p.Settings},
		ConnectionsPart{p.Connections}, SchedulesPart{p.Schedules}}
}

// Alter makes a step of a plugin's migrateData on its collections
// (ExtHost.alter).
func (p *Parts) Alter(ctx context.Context, plugin string, a exthost.Alter) error {
	return p.Data.Alter(ctx, plugin, data.Step{Op: a.Op, Collection: a.Collection, From: a.From, To: a.To, Field: a.Field})
}

// Leader is the parts' background work, run only on the leader.
func (p *Parts) Leader() []func(ctx context.Context) error {
	return []func(ctx context.Context) error{p.Data.Run, p.Schedules.Run, p.Hooks.Run, p.Blobs.Run, p.Messages.Run}
}

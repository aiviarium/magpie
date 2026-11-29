package runtime

import (
	"context"

	"github.com/aiviarium/rookery/platform/data"
	"github.com/aiviarium/rookery/platform/plugins"
	"github.com/aiviarium/rookery/platform/rawsql"
)

// DataPart installs a plugin's collections and migrations.
type DataPart struct{ Data *data.Data }

func (p DataPart) Install(ctx context.Context, in plugins.Installing) error {
	ms := make([]data.Migration, len(in.Migrations))
	for i, m := range in.Migrations {
		ms[i] = data.Migration{Version: m.Version, File: m.File, Body: m.Body}
	}
	return p.Data.Install(ctx, in.Plugin, in.Manifest, data.InstallOptions{Migrations: ms,
		Transform: func(ctx context.Context, _, step string) error { return in.Transform(ctx, "", step) }})
}

func (p DataPart) Uninstall(ctx context.Context, plugin string, purge bool) error {
	return p.Data.Uninstall(ctx, plugin, purge)
}

// SQLPart provisions a plugin's Postgres role, schema grants and SQL
// migrations.
type SQLPart struct{ SQL *rawsql.SQL }

func (p SQLPart) Install(ctx context.Context, in plugins.Installing) error {
	return p.SQL.Provision(ctx, in.Plugin, in.Manifest)
}

func (p SQLPart) Uninstall(ctx context.Context, plugin string, _ bool) error {
	return p.SQL.Deprovision(ctx, plugin)
}

// Declarer is settings.Settings or connections.Connections: what a
// manifest declares (settings, connection types).
type Declarer interface {
	Declare(ctx context.Context, plugin string, manifest []byte) error
	Forget(ctx context.Context, plugin string, purge bool) error
}

// DeclarePart records a plugin's declarations.
type DeclarePart struct{ D Declarer }

func (p DeclarePart) Install(ctx context.Context, in plugins.Installing) error {
	return p.D.Declare(ctx, in.Plugin, in.Manifest)
}

func (p DeclarePart) Uninstall(ctx context.Context, plugin string, purge bool) error {
	return p.D.Forget(ctx, plugin, purge)
}

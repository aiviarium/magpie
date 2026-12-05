// Package apps keeps what apps declare about themselves (magpie.apps): an
// app's collections and kinds of space (package data) and its settings
// (package settings) in one declaration, with its version and who made
// it. A declaration is whole: running it again changes nothing, and what
// it leaves out stays unless it asks to prune, as PocketBase's import of
// collections does with deleteMissing. Removing an app keeps its rows and
// values unless asked to purge them.
//
// Who may declare what is the facet's to decide (facets/apps.go).
package apps

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/data"
	"github.com/aiviarium/magpie/internal/dbtx"
	"github.com/aiviarium/magpie/settings"
)

// Options configure New.
type Options struct {
	Pool     *pgxpool.Pool
	Data     *data.Data
	Settings *settings.Settings
}

// Apps keeps the apps' declarations.
type Apps struct{ o Options }

// New makes Apps.
func New(o Options) (*Apps, error) {
	if o.Pool == nil || o.Data == nil || o.Settings == nil {
		return nil, errors.New("apps: a pool, the data and the settings are required")
	}
	return &Apps{o: o}, nil
}

// Declaration is what an app declares.
type Declaration struct {
	Namespace   string
	Version     string
	Collections []data.CollectionDef
	SpaceKinds  []data.SpaceKindDef
	Settings    []settings.Declaration
	// Prune also removes the collections and settings it no longer
	// lists. A collection that holds rows is not removed: the declaration
	// fails with ErrPrecondition and changes nothing.
	Prune bool
	// By is who declares it.
	By string
}

// App is an app as it declared itself.
type App struct {
	Namespace   string
	Version     string
	DeclaredBy  string
	DeclaredAt  time.Time
	Collections []string
	SpaceKinds  []string
	Settings    []string
}

// MaxVersion is the longest version an app may give.
const MaxVersion = 100

// Declare applies a declaration and answers the app as it now is.
func (a *Apps) Declare(ctx context.Context, d Declaration) (App, error) {
	if err := a.check(d.Namespace); err != nil {
		return App{}, err
	}
	if d.Version == "" || len(d.Version) > MaxVersion {
		return App{}, fmt.Errorf("%w: an app gives a version of 1 to %d characters", api.ErrInvalid, MaxVersion)
	}
	stored, err := a.o.Data.Declared(ctx, d.Namespace)
	if err != nil {
		return App{}, err
	}
	// What it leaves out stays declared, and with Prune goes once the
	// rest has applied; Install sees it either way, so a change it cannot
	// make fails before anything is dropped.
	cols := slices.Clone(d.Collections)
	var drop []string
	for _, s := range stored {
		if slices.ContainsFunc(d.Collections, func(c data.CollectionDef) bool { return c.Name == s.Name }) {
			continue
		}
		cols = append(cols, s)
		if d.Prune {
			drop = append(drop, s.Name)
		}
	}
	decls := slices.Clone(d.Settings)
	if !d.Prune {
		had, err := a.o.Settings.Declared(ctx, d.Namespace)
		if err != nil {
			return App{}, err
		}
		for _, s := range had {
			if !slices.ContainsFunc(decls, func(n settings.Declaration) bool { return n.Key == s.Key }) {
				decls = append(decls, s)
			}
		}
	}
	if err := settings.CheckDeclarations(d.Namespace, decls); err != nil {
		return App{}, err
	}
	for _, name := range drop {
		full, err := a.o.Data.Holds(ctx, d.Namespace, name)
		if err != nil {
			return App{}, err
		}
		if full {
			return App{}, &data.SchemaError{Differences: []data.Difference{{Collection: name, Description: "holds rows, so it is not pruned"}}}
		}
	}
	if err := a.o.Data.Install(ctx, d.Namespace, data.Declarations{Collections: cols, SpaceKinds: d.SpaceKinds}); err != nil {
		return App{}, err
	}
	for _, name := range drop {
		if err := a.o.Data.DropEmpty(ctx, d.Namespace, name); err != nil {
			return App{}, err
		}
	}
	if err := a.o.Settings.Declare(ctx, d.Namespace, decls); err != nil {
		return App{}, err
	}
	if _, err := dbtx.On(ctx, a.o.Pool).Exec(ctx, `INSERT INTO magpie.apps (namespace, version, declared_by) VALUES ($1, $2, $3)
		ON CONFLICT (namespace) DO UPDATE SET version = EXCLUDED.version, declared_by = EXCLUDED.declared_by, declared_at = now()`,
		d.Namespace, d.Version, d.By); err != nil {
		return App{}, err
	}
	return a.Get(ctx, d.Namespace)
}

// check refuses a namespace no app may declare.
func (a *Apps) check(ns string) error {
	if err := data.ValidApp(ns); err != nil {
		return err
	}
	if ns == data.Magpie || a.o.Settings.Builtin(ns) {
		return fmt.Errorf("%w: %s is Magpie's own namespace", api.ErrInvalid, ns)
	}
	return nil
}

// Get answers one app; ErrNotFound when it never declared itself or was
// removed.
func (a *Apps) Get(ctx context.Context, ns string) (App, error) {
	var out App
	err := dbtx.On(ctx, a.o.Pool).QueryRow(ctx, "SELECT namespace, version, declared_by, declared_at FROM magpie.apps WHERE namespace = $1", ns).
		Scan(&out.Namespace, &out.Version, &out.DeclaredBy, &out.DeclaredAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return App{}, fmt.Errorf("%w: no app %s", api.ErrNotFound, ns)
	}
	if err != nil {
		return App{}, err
	}
	return out, a.fill(ctx, &out)
}

// List answers every app, by namespace.
func (a *Apps) List(ctx context.Context) ([]App, error) {
	rows, err := dbtx.On(ctx, a.o.Pool).Query(ctx, "SELECT namespace, version, declared_by, declared_at FROM magpie.apps ORDER BY namespace")
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (App, error) {
		var x App
		return x, r.Scan(&x.Namespace, &x.Version, &x.DeclaredBy, &x.DeclaredAt)
	})
	if err != nil {
		return nil, err
	}
	for i := range out {
		if err := a.fill(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// fill adds what an app declared: its collections, kinds of space and
// settings, by name.
func (a *Apps) fill(ctx context.Context, x *App) error {
	cols, err := a.o.Data.Declared(ctx, x.Namespace)
	if err != nil {
		return err
	}
	x.Collections = []string{}
	for _, c := range cols {
		x.Collections = append(x.Collections, c.Name)
	}
	slices.Sort(x.Collections)
	kinds, err := a.o.Data.SpaceKinds(ctx)
	if err != nil {
		return err
	}
	x.SpaceKinds = []string{}
	for _, k := range kinds {
		if k.App == x.Namespace {
			x.SpaceKinds = append(x.SpaceKinds, k.Kind)
		}
	}
	decls, err := a.o.Settings.Declared(ctx, x.Namespace)
	if err != nil {
		return err
	}
	x.Settings = []string{}
	for _, d := range decls {
		x.Settings = append(x.Settings, d.Key)
	}
	return nil
}

// Remove takes an app away: its collections stop being served and its
// settings declared. Its rows and values stay, so declaring it again
// brings them back, unless purge drops them. It answers whether there
// was an app.
func (a *Apps) Remove(ctx context.Context, ns string, purge bool) (bool, error) {
	if err := a.check(ns); err != nil {
		return false, err
	}
	tag, err := dbtx.On(ctx, a.o.Pool).Exec(ctx, "DELETE FROM magpie.apps WHERE namespace = $1", ns)
	if err != nil {
		return false, err
	}
	if err := a.o.Data.Uninstall(ctx, ns, purge); err != nil {
		return false, err
	}
	if err := a.o.Settings.Forget(ctx, ns, purge); err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

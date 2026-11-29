// Package data is the platform's data layer: spaces, the collections
// plugins declare (tables in the schema p_<plugin>), their rows with the
// structured filter, search, history, the trash, batches in one
// transaction, the change feed and live queries.
//
// Every read and write acts for an api.Actor and is checked here:
//
//   - Rows of a space-scoped collection by the actor's level on the space
//     (space://<hex>), against the collection's access levels (read view,
//     write use and delete as write by default).
//   - Rows of a user-scoped collection belong to one person, who alone
//     sees them.
//   - Rows of a global collection by the actor's level on the plugin
//     (plugin://<id>) or on the row itself (row://<plugin>/<collection>/<hex>),
//     whose owner its creator is.
//   - Rookery itself and the local socket hold every level. A plugin's
//     host half serving no one holds every level on its own collections;
//     acting for a person, it holds what the person holds. A collection
//     with access.admin is for administrators and the plugin alone.
//
// The table layout: id uuid, space_id,
// user_id, created_at, updated_at, created_by and updated_by (principals,
// as text), rev, deleted_at, _search (tsvector), then one column per field
// named as the field. A log has seq, id, space_id, user_id, created_at,
// created_by and its fields. Unlike the Rust store, a log is not
// partitioned: retention deletes old rows.
package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

// Signals tells of changes by key, as the store's listener hears them
// (store.Store implements it).
type Signals interface {
	Signal(ctx context.Context, key string) <-chan struct{}
}

// Options configure New.
type Options struct {
	Pool     *pgxpool.Pool
	Platform api.Facilities
	// Signals wakes live queries and the change feed; nil polls.
	Signals Signals
	// Poll is how often live queries and the feed look for changes
	// without a signal (default 2 s; 200 ms without Signals).
	Poll time.Duration
	Log  *slog.Logger
}

// Data is the data layer.
type Data struct {
	o   Options
	log *slog.Logger

	mu    sync.RWMutex
	colls map[string]*Collection // plugin/name
}

// Collection is a declared collection.
type Collection struct {
	Plugin string
	Def    CollectionDef
	schema string
	Table  string // schema.table, quoted
}

func newCollection(plugin string, d CollectionDef) *Collection {
	s := Schema(plugin)
	return &Collection{Plugin: plugin, Def: d, schema: s, Table: quote(s) + "." + quote(d.Name)}
}

// New makes the data layer.
func New(o Options) (*Data, error) {
	if o.Pool == nil || o.Platform == nil {
		return nil, errors.New("data: a pool and the facilities are required")
	}
	if o.Poll <= 0 {
		o.Poll = 2 * time.Second
		if o.Signals == nil {
			o.Poll = 200 * time.Millisecond
		}
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Data{o: o, log: o.Log, colls: map[string]*Collection{}}, nil
}

// reload reads every declared collection.
func (d *Data) reload(ctx context.Context) error {
	rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, "SELECT plugin, collections FROM rookery.plugin_schemas WHERE installed")
	if err != nil {
		return err
	}
	defer rows.Close()
	m := map[string]*Collection{}
	for rows.Next() {
		var plugin string
		var raw []byte
		if err := rows.Scan(&plugin, &raw); err != nil {
			return err
		}
		defs, err := ParseCollections(raw)
		if err != nil {
			d.log.Error("a stored collection does not parse", "plugin", plugin, "err", err)
			continue
		}
		for _, def := range defs {
			m[plugin+"/"+def.Name] = newCollection(plugin, def)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	d.colls = m
	d.mu.Unlock()
	return nil
}

// Collection returns a declared collection.
func (d *Data) Collection(ctx context.Context, plugin, name string) (*Collection, error) {
	d.mu.RLock()
	c := d.colls[plugin+"/"+name]
	d.mu.RUnlock()
	if c != nil {
		return c, nil
	}
	if err := d.reload(ctx); err != nil {
		return nil, err
	}
	d.mu.RLock()
	c = d.colls[plugin+"/"+name]
	d.mu.RUnlock()
	if c == nil {
		return nil, fmt.Errorf("no collection %s.%s: %w", plugin, name, api.ErrNotFound)
	}
	return c, nil
}

// Collections returns the declared collections, of one plugin or of all
// (""), by plugin and name.
func (d *Data) Collections(ctx context.Context, plugin string) ([]*Collection, error) {
	if err := d.reload(ctx); err != nil {
		return nil, err
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	var out []*Collection
	for _, c := range d.colls {
		if plugin == "" || c.Plugin == plugin {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Plugin != out[j].Plugin {
			return out[i].Plugin < out[j].Plugin
		}
		return out[i].Def.Name < out[j].Def.Name
	})
	return out, nil
}

// byScheme finds the entity collection of a URI scheme.
func (d *Data) byScheme(scheme string) *Collection {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, c := range d.colls {
		if c.Def.Entity != nil && c.Def.Entity.Scheme == scheme {
			return c
		}
	}
	return nil
}

// ---- installing a plugin's data

// Migration is one numbered migration of a plugin, a file of its
// migrations/ folder such as 0002.json.
type Migration struct {
	Version int64
	File    string
	// Body is the file: {"steps": [...], "onInstall": bool}.
	Body []byte
}

// InstallOptions are what Install takes besides the manifest.
type InstallOptions struct {
	// Migrations are the plugin's migrations, in any order.
	Migrations []Migration
	// Transform runs a transform step's TypeScript (migrations/<step>.ts)
	// in the extension host. Nil refuses migrations with one.
	Transform func(ctx context.Context, plugin, step string) error
}

// Declarations are what a plugin keeps in the platform's data: its
// collections and the kinds of space it brings.
type Declarations struct {
	Collections []CollectionDef `json:"collections"`
	SpaceKinds  []SpaceKindDef  `json:"spaceKinds"`
}

// SpaceKindDef is a kind of space a plugin brings.
type SpaceKindDef struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// ParseDeclarations reads declarations written as JSON and checks them.
func ParseDeclarations(b []byte) (Declarations, error) {
	var raw struct {
		Collections json.RawMessage `json:"collections"`
		SpaceKinds  []SpaceKindDef  `json:"spaceKinds"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return Declarations{}, fmt.Errorf("the declarations: %v: %w", err, api.ErrInvalid)
	}
	cols, err := ParseCollections(raw.Collections)
	if err != nil {
		return Declarations{}, err
	}
	return Declarations{Collections: cols, SpaceKinds: raw.SpaceKinds}, nil
}

// lockPlugin serializes changes to one plugin's collections.
func lockPlugin(ctx context.Context, tx pgx.Tx, plugin string) error {
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '10s'"); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('rookery.plugin:' || $1, 0))", plugin)
	return err
}

// Install applies a plugin's data: its manifest migrations that have not
// run, then its declared collections, which may only grow (new
// collections, fields, indexes, enum values); any other change needs a
// migration, and Install says which. It also records the kinds of space
// the plugin contributes. Running it again changes nothing.
func (d *Data) Install(ctx context.Context, plugin string, decl Declarations, o InstallOptions) error {
	if err := ValidPlugin(plugin); err != nil {
		return err
	}
	if plugin == Rookery {
		return fmt.Errorf("rookery is Rookery's own namespace: %w", api.ErrInvalid)
	}
	defs := decl.Collections
	if err := checkCollections(defs); err != nil {
		return err
	}
	migs, err := parseMigrations(o.Migrations)
	if err != nil {
		return err
	}
	var known int
	if err := dbtx.On(ctx, d.o.Pool).QueryRow(ctx, "SELECT count(*) FROM rookery.plugin_schemas WHERE plugin = $1", plugin).Scan(&known); err != nil {
		return err
	}
	post, err := d.migrate(ctx, plugin, migs, o.Transform)
	if err != nil {
		return err
	}
	err = dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockPlugin(ctx, tx, plugin); err != nil {
			return err
		}
		if err := d.apply(ctx, tx, plugin, defs); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE rookery.plugin_schemas SET installed = true WHERE plugin = $1", plugin); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.space_kinds WHERE plugin = $1", plugin); err != nil {
			return err
		}
		for _, k := range decl.SpaceKinds {
			if k.ID == "" || k.Title == "" {
				return fmt.Errorf("a space kind of %s has an id and a title: %w", plugin, api.ErrInvalid)
			}
			var desc *string
			if k.Description != "" {
				desc = &k.Description
			}
			if _, err := tx.Exec(ctx, `INSERT INTO rookery.space_kinds (plugin, kind, label, description) VALUES ($1, $2, $3, $4)
				ON CONFLICT DO NOTHING`, plugin, k.ID, k.Title, desc); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := d.reload(ctx); err != nil {
		return err
	}
	if known == 0 {
		// plugin://<id> holds the global rows: everyone signed in may use
		// them, until an administrator narrows that.
		for i := range defs {
			if defs[i].scope() == ScopeGlobal {
				if _, err := d.o.Platform.Access().Grant(ctx, api.ResourceGrant{Resource: PluginURI(plugin), Principal: "*",
					Level: api.LevelUse, CreatedBy: "system:rookery"}); err != nil {
					return err
				}
				break
			}
		}
	}
	for _, name := range post {
		if err := o.Transform(ctx, plugin, name); err != nil {
			return fmt.Errorf("the transform step %s of %s: %w", name, plugin, err)
		}
	}
	return nil
}

// apply makes the declared collections, in a transaction holding the
// plugin's lock.
func (d *Data) apply(ctx context.Context, tx pgx.Tx, plugin string, defs []CollectionDef) error {
	// Entity schemes are unique across plugins.
	rows, err := tx.Query(ctx, `SELECT plugin, c->'entity'->>'scheme' FROM rookery.plugin_schemas, jsonb_array_elements(collections) c
		WHERE plugin <> $1 AND c->'entity'->>'scheme' IS NOT NULL`, plugin)
	if err != nil {
		return err
	}
	taken := map[string]string{}
	for rows.Next() {
		var p, s string
		if err := rows.Scan(&p, &s); err != nil {
			rows.Close()
			return err
		}
		taken[s] = p
	}
	rows.Close()
	for _, def := range defs {
		if def.Entity != nil {
			if other, ok := taken[def.Entity.Scheme]; ok {
				return fmt.Errorf("scheme %s is already used by plugin %s: %w", def.Entity.Scheme, other, api.ErrExists)
			}
		}
	}
	stored, err := loadStored(ctx, tx, plugin)
	if err != nil {
		return err
	}
	var diffs []Difference
	for _, s := range stored {
		found := false
		for _, n := range defs {
			found = found || n.Name == s.Name
		}
		if !found {
			diffs = append(diffs, Difference{s.Name, "", "was removed; drop it with a migration"})
		}
	}
	type step struct {
		c    *Collection
		plan *alterPlan
	}
	var steps []step
	for _, def := range defs {
		nc := newCollection(plugin, def)
		var old *CollectionDef
		for i := range stored {
			if stored[i].Name == def.Name {
				old = &stored[i]
			}
		}
		if old == nil {
			steps = append(steps, step{nc, nil})
			continue
		}
		plan, ds := diff(newCollection(plugin, *old), nc)
		diffs = append(diffs, ds...)
		steps = append(steps, step{nc, &plan})
	}
	if len(diffs) > 0 {
		msgs := make([]string, len(diffs))
		for i, x := range diffs {
			msgs[i] = x.String()
		}
		return &SchemaError{Differences: diffs, msg: fmt.Sprintf("the collections of %s changed in ways that need a migration: %s",
			plugin, strings.Join(msgs, "; "))}
	}
	if stored != nil && sameDefs(stored, defs) {
		return nil
	}
	if _, err := tx.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+quote(Schema(plugin))); err != nil {
		return err
	}
	for _, s := range steps {
		if s.plan == nil {
			for _, q := range s.c.createSQL() {
				if _, err := tx.Exec(ctx, q); err != nil {
					return fmt.Errorf("collection %s: %w", s.c.Def.Name, err)
				}
			}
			continue
		}
		for i := range s.plan.addFields {
			if _, err := tx.Exec(ctx, "ALTER TABLE "+s.c.Table+" ADD COLUMN "+columnSQL(&s.plan.addFields[i])); err != nil {
				return err
			}
		}
		for _, n := range s.plan.dropIndexes {
			if _, err := tx.Exec(ctx, "DROP INDEX IF EXISTS "+quote(s.c.schema)+"."+quote(n)); err != nil {
				return err
			}
		}
		for _, ix := range s.plan.createIndexes {
			if _, err := tx.Exec(ctx, ix.create); err != nil {
				if isUnique(err) {
					return fmt.Errorf("%s: existing rows break a new unique index: %w", s.c.Def.Name, api.ErrConflict)
				}
				return err
			}
		}
		if s.plan.reindexSearch {
			if err := reindexSearch(ctx, tx, s.c); err != nil {
				return err
			}
		}
	}
	return saveStored(ctx, tx, plugin, defs)
}

// SchemaError lists the changes Install cannot make without a migration.
type SchemaError struct {
	Differences []Difference
	msg         string
}

func (e *SchemaError) Error() string { return e.msg }

// Unwrap makes it an api.ErrPrecondition.
func (e *SchemaError) Unwrap() error { return api.ErrPrecondition }

func loadStored(ctx context.Context, q pgx.Tx, plugin string) ([]CollectionDef, error) {
	var raw []byte
	err := q.QueryRow(ctx, "SELECT collections FROM rookery.plugin_schemas WHERE plugin = $1", plugin).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defs, err := ParseCollections(raw)
	if defs == nil && err == nil {
		defs = []CollectionDef{}
	}
	return defs, err
}

func saveStored(ctx context.Context, tx pgx.Tx, plugin string, defs []CollectionDef) error {
	if defs == nil {
		defs = []CollectionDef{}
	}
	raw, err := json.Marshal(defs)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO rookery.plugin_schemas (plugin, collections) VALUES ($1, $2::jsonb)
		ON CONFLICT (plugin) DO UPDATE SET collections = EXCLUDED.collections, updated_at = now()`, plugin, string(raw))
	return err
}

func reindexSearch(ctx context.Context, tx pgx.Tx, c *Collection) error {
	if c.Def.IsLog() {
		return nil
	}
	var parts []string
	for i := range c.Def.Fields {
		f := &c.Def.Fields[i]
		if !f.Search {
			continue
		}
		if f.Type == "richtext" {
			parts = append(parts, "coalesce(jsonb_path_query_array("+quote(f.Name)+", 'strict $.**.text')::text, '')")
		} else {
			parts = append(parts, "coalesce("+quote(f.Name)+", '')")
		}
	}
	expr := "NULL"
	if len(parts) > 0 {
		expr = "to_tsvector('simple', " + strings.Join(parts, " || ' ' || ") + ")"
	}
	_, err := tx.Exec(ctx, "UPDATE "+c.Table+" SET _search = "+expr)
	return err
}

// Uninstall forgets a plugin's collections and space kinds. Its data
// stays unless purge is set, which drops its schema with every table in
// it.
func (d *Data) Uninstall(ctx context.Context, plugin string, purge bool) error {
	if err := ValidPlugin(plugin); err != nil {
		return err
	}
	err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockPlugin(ctx, tx, plugin); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.space_kinds WHERE plugin = $1", plugin); err != nil {
			return err
		}
		if !purge {
			_, err := tx.Exec(ctx, "UPDATE rookery.plugin_schemas SET installed = false WHERE plugin = $1", plugin)
			return err
		}
		for _, q := range []string{
			"DROP SCHEMA IF EXISTS " + quote(Schema(plugin)) + " CASCADE",
			"DELETE FROM rookery.plugin_schemas WHERE plugin = $1",
			"DELETE FROM rookery.plugin_migrations WHERE plugin = $1",
			"DELETE FROM rookery.sequences WHERE plugin = $1",
			"DELETE FROM rookery.history WHERE plugin = $1",
			"DELETE FROM rookery.changes WHERE plugin = $1",
		} {
			var err error
			if strings.Contains(q, "$1") {
				_, err = tx.Exec(ctx, q, plugin)
			} else {
				_, err = tx.Exec(ctx, q)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return d.reload(ctx)
}

// Run does the data layer's upkeep while this server leads: it drops
// rows of logs past their retention, the change feed older than a week,
// and expired idempotency keys, every few minutes.
func (d *Data) Run(ctx context.Context) error {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		if err := d.upkeep(ctx); err != nil && ctx.Err() == nil {
			d.log.Warn("data upkeep failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// FeedRetention is how long the change feed keeps changes.
const FeedRetention = 7 * 24 * time.Hour

func (d *Data) upkeep(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, err := dbtx.On(cctx, d.o.Pool).Exec(cctx, "DELETE FROM rookery.idempotency WHERE expires_at < now()"); err != nil {
		return err
	}
	err := dbtx.Begin(cctx, d.o.Pool, func(cctx context.Context, tx pgx.Tx) error {
		var through *int64
		if err := tx.QueryRow(cctx, "SELECT max(seq) FROM rookery.changes WHERE at < $1", time.Now().Add(-FeedRetention)).Scan(&through); err != nil || through == nil {
			return err
		}
		if _, err := tx.Exec(cctx, "DELETE FROM rookery.changes WHERE seq <= $1", *through); err != nil {
			return err
		}
		_, err := tx.Exec(cctx, "UPDATE rookery.change_counter SET trimmed_through = greatest(trimmed_through, $1)", *through)
		return err
	})
	if err != nil {
		return err
	}
	cs, err := d.Collections(cctx, "")
	if err != nil {
		return err
	}
	for _, c := range cs {
		if c.Def.IsLog() && c.Def.Retention != nil {
			if _, err := dbtx.On(cctx, d.o.Pool).Exec(cctx, "DELETE FROM "+c.Table+" WHERE created_at < $1",
				time.Now().Add(-time.Duration(c.Def.Retention.Days)*24*time.Hour)); err != nil {
				return err
			}
		}
	}
	return nil
}

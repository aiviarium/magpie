// Package data is the platform's data layer: spaces, the collections
// apps declare (tables in the schema p_<app>), their rows with the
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
//   - Rows of a global collection by the actor's level on the app
//     (app://<id>) or on the row itself (row://<app>/<collection>/<hex>),
//     whose owner its creator is.
//   - Magpie itself and the local socket hold every level. An app's
//     host half serving no one holds every level on its own collections;
//     acting for a person, it holds what the person holds. A collection
//     with access.admin is for administrators and the app alone.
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

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/dbtx"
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
	colls map[string]*Collection // app/name
}

// Collection is a declared collection.
type Collection struct {
	App    string
	Def    CollectionDef
	schema string
	Table  string // schema.table, quoted
}

func newCollection(app string, d CollectionDef) *Collection {
	s := Schema(app)
	return &Collection{App: app, Def: d, schema: s, Table: quote(s) + "." + quote(d.Name)}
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
	rows, err := dbtx.On(ctx, d.o.Pool).Query(ctx, "SELECT app, collections FROM magpie.app_schemas WHERE installed")
	if err != nil {
		return err
	}
	defer rows.Close()
	m := map[string]*Collection{}
	for rows.Next() {
		var app string
		var raw []byte
		if err := rows.Scan(&app, &raw); err != nil {
			return err
		}
		defs, err := ParseCollections(raw)
		if err != nil {
			d.log.Error("a stored collection does not parse", "app", app, "err", err)
			continue
		}
		for _, def := range defs {
			m[app+"/"+def.Name] = newCollection(app, def)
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
func (d *Data) Collection(ctx context.Context, app, name string) (*Collection, error) {
	d.mu.RLock()
	c := d.colls[app+"/"+name]
	d.mu.RUnlock()
	if c != nil {
		return c, nil
	}
	if err := d.reload(ctx); err != nil {
		return nil, err
	}
	d.mu.RLock()
	c = d.colls[app+"/"+name]
	d.mu.RUnlock()
	if c == nil {
		return nil, fmt.Errorf("no collection %s.%s: %w", app, name, api.ErrNotFound)
	}
	return c, nil
}

// Collections returns the declared collections, of one app or of all
// (""), by app and name.
func (d *Data) Collections(ctx context.Context, app string) ([]*Collection, error) {
	if err := d.reload(ctx); err != nil {
		return nil, err
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	var out []*Collection
	for _, c := range d.colls {
		if app == "" || c.App == app {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].App != out[j].App {
			return out[i].App < out[j].App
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

// ---- installing an app's data

// Declarations are what an app keeps in the platform's data: its
// collections and the kinds of space it brings.
type Declarations struct {
	Collections []CollectionDef `json:"collections"`
	SpaceKinds  []SpaceKindDef  `json:"spaceKinds"`
}

// SpaceKindDef is a kind of space an app brings.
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

// lockApp serializes changes to one app's collections.
func lockApp(ctx context.Context, tx pgx.Tx, app string) error {
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '10s'"); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('magpie.app:' || $1, 0))", app)
	return err
}

// Install applies an app's declared collections, which may only grow
// (new collections, fields, indexes, enum values); any other change needs
// a step (Alter) first, and Install says which. It also records the kinds of space the app contributes.
// Running it again changes nothing.
func (d *Data) Install(ctx context.Context, app string, decl Declarations) error {
	if err := ValidApp(app); err != nil {
		return err
	}
	if app == Magpie {
		return fmt.Errorf("magpie is Magpie's own namespace: %w", api.ErrInvalid)
	}
	defs := decl.Collections
	if err := checkCollections(defs); err != nil {
		return err
	}
	var known int
	if err := dbtx.On(ctx, d.o.Pool).QueryRow(ctx, "SELECT count(*) FROM magpie.app_schemas WHERE app = $1", app).Scan(&known); err != nil {
		return err
	}
	err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockApp(ctx, tx, app); err != nil {
			return err
		}
		if err := d.apply(ctx, tx, app, defs); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE magpie.app_schemas SET installed = true WHERE app = $1", app); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM magpie.space_kinds WHERE app = $1", app); err != nil {
			return err
		}
		for _, k := range decl.SpaceKinds {
			if k.ID == "" || k.Title == "" {
				return fmt.Errorf("a space kind of %s has an id and a title: %w", app, api.ErrInvalid)
			}
			var desc *string
			if k.Description != "" {
				desc = &k.Description
			}
			if _, err := tx.Exec(ctx, `INSERT INTO magpie.space_kinds (app, kind, label, description) VALUES ($1, $2, $3, $4)
				ON CONFLICT DO NOTHING`, app, k.ID, k.Title, desc); err != nil {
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
		// app://<id> holds the global rows: everyone signed in may use
		// them, until an administrator narrows that.
		for i := range defs {
			if defs[i].scope() == ScopeGlobal {
				if _, err := d.o.Platform.Access().Grant(ctx, api.ResourceGrant{Resource: AppURI(app), Principal: "*",
					Level: api.LevelUse, CreatedBy: "system:magpie"}); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

// apply makes the declared collections, in a transaction holding the
// app's lock.
func (d *Data) apply(ctx context.Context, tx pgx.Tx, app string, defs []CollectionDef) error {
	// Entity schemes are unique across apps.
	rows, err := tx.Query(ctx, `SELECT app, c->'entity'->>'scheme' FROM magpie.app_schemas, jsonb_array_elements(collections) c
		WHERE app <> $1 AND c->'entity'->>'scheme' IS NOT NULL`, app)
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
				return fmt.Errorf("scheme %s is already used by app %s: %w", def.Entity.Scheme, other, api.ErrExists)
			}
		}
	}
	stored, err := loadStored(ctx, tx, app)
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
			diffs = append(diffs, Difference{s.Name, "", "was removed; declare it again, or prune it once it holds no rows"})
		}
	}
	type step struct {
		c    *Collection
		plan *alterPlan
	}
	var steps []step
	for _, def := range defs {
		nc := newCollection(app, def)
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
		plan, ds := diff(newCollection(app, *old), nc)
		diffs = append(diffs, ds...)
		steps = append(steps, step{nc, &plan})
	}
	if len(diffs) > 0 {
		msgs := make([]string, len(diffs))
		for i, x := range diffs {
			msgs[i] = x.String()
		}
		return &SchemaError{Differences: diffs, msg: fmt.Sprintf("the collections of %s changed in ways a declaration cannot make: %s",
			app, strings.Join(msgs, "; "))}
	}
	if stored != nil && sameDefs(stored, defs) {
		return nil
	}
	if _, err := tx.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+quote(Schema(app))); err != nil {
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
	return saveStored(ctx, tx, app, defs)
}

// SchemaError lists the changes Install cannot make without steps (Alter).
type SchemaError struct {
	Differences []Difference
	msg         string
}

func (e *SchemaError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	msgs := make([]string, len(e.Differences))
	for i, x := range e.Differences {
		msgs[i] = x.String()
	}
	return strings.Join(msgs, "; ")
}

// Unwrap makes it an api.ErrPrecondition.
func (e *SchemaError) Unwrap() error { return api.ErrPrecondition }

func loadStored(ctx context.Context, q pgx.Tx, app string) ([]CollectionDef, error) {
	var raw []byte
	err := q.QueryRow(ctx, "SELECT collections FROM magpie.app_schemas WHERE app = $1", app).Scan(&raw)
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

func saveStored(ctx context.Context, tx pgx.Tx, app string, defs []CollectionDef) error {
	if defs == nil {
		defs = []CollectionDef{}
	}
	raw, err := json.Marshal(defs)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO magpie.app_schemas (app, collections) VALUES ($1, $2::jsonb)
		ON CONFLICT (app) DO UPDATE SET collections = EXCLUDED.collections, updated_at = now()`, app, string(raw))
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

// Uninstall forgets an app's collections and space kinds. Its data
// stays unless purge is set, which drops its schema with every table in
// it.
func (d *Data) Uninstall(ctx context.Context, app string, purge bool) error {
	if err := ValidApp(app); err != nil {
		return err
	}
	err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockApp(ctx, tx, app); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM magpie.space_kinds WHERE app = $1", app); err != nil {
			return err
		}
		if !purge {
			_, err := tx.Exec(ctx, "UPDATE magpie.app_schemas SET installed = false WHERE app = $1", app)
			return err
		}
		for _, q := range []string{
			"DROP SCHEMA IF EXISTS " + quote(Schema(app)) + " CASCADE",
			"DELETE FROM magpie.app_schemas WHERE app = $1",
			"DELETE FROM magpie.sequences WHERE app = $1",
			"DELETE FROM magpie.history WHERE app = $1",
			"DELETE FROM magpie.changes WHERE app = $1",
		} {
			var err error
			if strings.Contains(q, "$1") {
				_, err = tx.Exec(ctx, q, app)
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
	if _, err := dbtx.On(cctx, d.o.Pool).Exec(cctx, "DELETE FROM magpie.idempotency WHERE expires_at < now()"); err != nil {
		return err
	}
	err := dbtx.Begin(cctx, d.o.Pool, func(cctx context.Context, tx pgx.Tx) error {
		var through *int64
		if err := tx.QueryRow(cctx, "SELECT max(seq) FROM magpie.changes WHERE at < $1", time.Now().Add(-FeedRetention)).Scan(&through); err != nil || through == nil {
			return err
		}
		if _, err := tx.Exec(cctx, "DELETE FROM magpie.changes WHERE seq <= $1", *through); err != nil {
			return err
		}
		_, err := tx.Exec(cctx, "UPDATE magpie.change_counter SET trimmed_through = greatest(trimmed_through, $1)", *through)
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

// Declared returns the collections an app declared, installed or not: nil
// when it declared none.
func (d *Data) Declared(ctx context.Context, app string) ([]CollectionDef, error) {
	var out []CollectionDef
	err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = loadStored(ctx, tx, app)
		return err
	})
	return out, err
}

// DropEmpty drops a collection an app declared, when it holds no rows; a
// SchemaError (ErrPrecondition) when it holds some. One it never declared
// is no change.
func (d *Data) DropEmpty(ctx context.Context, app, name string) error {
	err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockApp(ctx, tx, app); err != nil {
			return err
		}
		defs, err := loadStored(ctx, tx, app)
		if err != nil {
			return err
		}
		i := findDef(defs, name)
		if i < 0 {
			return nil
		}
		var rows bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+newCollection(app, defs[i]).Table+")").Scan(&rows); err != nil {
			return err
		}
		if rows {
			return &SchemaError{Differences: []Difference{{Collection: name, Description: "holds rows, so it is not dropped"}},
				msg: fmt.Sprintf("collection %s of %s holds rows; remove the app with purge to drop them", name, app)}
		}
		if defs, err = applyStep(ctx, tx, app, defs, Step{Op: "dropCollection", Collection: name}); err != nil {
			return err
		}
		return saveStored(ctx, tx, app, defs)
	})
	if err != nil {
		return err
	}
	return d.reload(ctx)
}

// Holds reports whether a collection an app declared holds rows, in its
// trash or out; false for one it never declared.
func (d *Data) Holds(ctx context.Context, app, name string) (bool, error) {
	defs, err := d.Declared(ctx, app)
	if err != nil {
		return false, err
	}
	i := findDef(defs, name)
	if i < 0 {
		return false, nil
	}
	var rows bool
	err = dbtx.On(ctx, d.o.Pool).QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+newCollection(app, defs[i]).Table+")").Scan(&rows)
	return rows, err
}

package data

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

// step is one step of a manifest migration (rust-final:crates/rookery-store
// collections/migrations.rs).
type step struct {
	Op         string    `json:"op"`
	Collection string    `json:"collection"`
	From       string    `json:"from"`
	To         string    `json:"to"`
	Field      fieldOrIn `json:"field"`
	Name       string    `json:"name"`
}

// fieldOrIn is a step's field: a name (dropField) or a definition
// (changeType).
type fieldOrIn struct {
	name string
	def  *FieldDef
}

func (f *fieldOrIn) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &f.name)
	}
	f.def = &FieldDef{}
	return json.Unmarshal(b, f.def)
}

type migration struct {
	Version   int64  `json:"version"`
	OnInstall bool   `json:"onInstall"`
	Steps     []step `json:"steps"`
}

func parseMigrations(ms []Migration) ([]migration, error) {
	out := make([]migration, 0, len(ms))
	seen := map[int64]string{}
	for _, m := range ms {
		var x migration
		d := json.NewDecoder(bytes.NewReader(m.Body))
		d.DisallowUnknownFields()
		if err := d.Decode(&x); err != nil {
			return nil, fmt.Errorf("migrations/%s: %v: %w", m.File, err, api.ErrInvalid)
		}
		if m.Version != 0 {
			x.Version = m.Version
		}
		if x.Version <= 0 {
			return nil, fmt.Errorf("migrations/%s has no version: %w", m.File, api.ErrInvalid)
		}
		if other, dup := seen[x.Version]; dup {
			return nil, fmt.Errorf("migrations/%s and %s share version %d: %w", other, m.File, x.Version, api.ErrInvalid)
		}
		seen[x.Version] = m.File
		for _, s := range x.Steps {
			switch s.Op {
			case "renameField", "dropField", "changeType", "renameCollection", "dropCollection", "purgeTrash", "transform":
			default:
				return nil, fmt.Errorf("migrations/%s: unknown step %q: %w", m.File, s.Op, api.ErrInvalid)
			}
			if s.Op == "transform" && !validIdent(s.Name, 64) {
				return nil, fmt.Errorf("migrations/%s: %q is no name of a transform step: %w", m.File, s.Name, api.ErrInvalid)
			}
		}
		out = append(out, x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// migrate runs the migrations that have not run. On a plugin's first
// install they are recorded as run, since its manifest already describes
// their result, and the transform steps of those marked onInstall are
// returned to run once the collections exist.
func (d *Data) migrate(ctx context.Context, plugin string, ms []migration, transform func(ctx context.Context, plugin, step string) error) ([]string, error) {
	var post []string
	fresh := false
	var done map[int64]bool
	err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockPlugin(ctx, tx, plugin); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM rookery.plugin_schemas WHERE plugin = $1", plugin).Scan(&n); err != nil {
			return err
		}
		fresh = n == 0
		done = map[int64]bool{}
		rows, err := tx.Query(ctx, "SELECT version FROM rookery.plugin_migrations WHERE plugin = $1", plugin)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v int64
			if err := rows.Scan(&v); err != nil {
				return err
			}
			done[v] = true
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		if done[m.Version] {
			continue
		}
		if fresh {
			if m.OnInstall {
				for _, s := range m.Steps {
					if s.Op == "transform" {
						post = append(post, s.Name)
					}
				}
			}
			if _, err := dbtx.On(ctx, d.o.Pool).Exec(ctx, "INSERT INTO rookery.plugin_migrations (plugin, version) VALUES ($1, $2) ON CONFLICT DO NOTHING",
				plugin, m.Version); err != nil {
				return nil, err
			}
			continue
		}
		if err := d.runMigration(ctx, plugin, m, transform); err != nil {
			return nil, fmt.Errorf("migration %d of %s: %w", m.Version, plugin, err)
		}
	}
	if len(post) > 0 && transform == nil {
		return nil, fmt.Errorf("%s has transform steps, and nothing runs them here: %w", plugin, api.ErrPrecondition)
	}
	return post, nil
}

// runMigration runs one migration's steps. The schema steps between two
// transforms commit together; a transform runs between, with the
// collections as the steps before it left them, and the migration is
// recorded once the last step is done.
func (d *Data) runMigration(ctx context.Context, plugin string, m migration, transform func(ctx context.Context, plugin, step string) error) error {
	var batch []step
	flush := func(last bool) error {
		err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
			if err := lockPlugin(ctx, tx, plugin); err != nil {
				return err
			}
			defs, err := loadStored(ctx, tx, plugin)
			if err != nil {
				return err
			}
			for _, s := range batch {
				if defs, err = applyStep(ctx, tx, plugin, defs, s); err != nil {
					return fmt.Errorf("%s: %w", s.Op, err)
				}
			}
			if len(batch) > 0 {
				if err := saveStored(ctx, tx, plugin, defs); err != nil {
					return err
				}
			}
			if last {
				_, err := tx.Exec(ctx, "INSERT INTO rookery.plugin_migrations (plugin, version) VALUES ($1, $2)", plugin, m.Version)
				return err
			}
			return nil
		})
		batch = nil
		if err == nil {
			err = d.reload(ctx)
		}
		return err
	}
	for _, s := range m.Steps {
		if s.Op != "transform" {
			batch = append(batch, s)
			continue
		}
		if err := flush(false); err != nil {
			return err
		}
		if transform == nil {
			return fmt.Errorf("the transform step %s needs the extension host: %w", s.Name, api.ErrPrecondition)
		}
		if err := transform(ctx, plugin, s.Name); err != nil {
			return fmt.Errorf("the transform step %s: %w", s.Name, err)
		}
	}
	return flush(true)
}

func findDef(defs []CollectionDef, name string) int {
	for i := range defs {
		if defs[i].Name == name {
			return i
		}
	}
	return -1
}

func applyStep(ctx context.Context, tx pgx.Tx, plugin string, defs []CollectionDef, s step) ([]CollectionDef, error) {
	coll := s.Collection
	if s.Op == "renameCollection" {
		coll = s.From
	}
	i := findDef(defs, coll)
	if i < 0 {
		return nil, fmt.Errorf("there is no collection %s: %w", coll, api.ErrInvalid)
	}
	c := newCollection(plugin, defs[i])
	def := &defs[i]
	fieldAt := func(name string) (int, error) {
		for j := range def.Fields {
			if def.Fields[j].Name == name {
				return j, nil
			}
		}
		return -1, fmt.Errorf("%s has no field %s: %w", def.Name, name, api.ErrInvalid)
	}
	exec := func(q string) error { _, err := tx.Exec(ctx, q); return err }
	switch s.Op {
	case "renameField":
		j, err := fieldAt(s.From)
		if err != nil {
			return nil, err
		}
		if !validIdent(s.To, 63) || reserved[s.To] || def.Field(s.To) != nil {
			return nil, fmt.Errorf("%q is no free field name: %w", s.To, api.ErrInvalid)
		}
		if err := exec("ALTER TABLE " + c.Table + " RENAME COLUMN " + quote(s.From) + " TO " + quote(s.To)); err != nil {
			return nil, err
		}
		def.Fields[j].Name = s.To
		renameIn(def, s.From, s.To)
	case "dropField":
		name := s.Field.name
		j, err := fieldAt(name)
		if err != nil {
			return nil, err
		}
		if err := exec("ALTER TABLE " + c.Table + " DROP COLUMN " + quote(name) + " CASCADE"); err != nil {
			return nil, err
		}
		def.Fields = append(def.Fields[:j], def.Fields[j+1:]...)
		dropFrom(def, name)
	case "changeType":
		if s.Field.def == nil {
			return nil, fmt.Errorf("changeType takes a field definition: %w", api.ErrInvalid)
		}
		nf := *s.Field.def
		j, err := fieldAt(nf.Name)
		if err != nil {
			return nil, err
		}
		if err := nf.check(); err != nil {
			return nil, fmt.Errorf("%v: %w", err, api.ErrInvalid)
		}
		if err := exec(fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE %s USING %s::%s", c.Table, quote(nf.Name), nf.sqlType(),
			quote(nf.Name), nf.sqlType())); err != nil {
			return nil, fmt.Errorf("a cast cannot convert the rows; use a transform: %v: %w", err, api.ErrInvalid)
		}
		def.Fields[j] = nf
	case "renameCollection":
		if !validIdent(s.To, 48) || findDef(defs, s.To) >= 0 {
			return nil, fmt.Errorf("%q is no free collection name: %w", s.To, api.ErrInvalid)
		}
		if err := exec("ALTER TABLE " + c.Table + " RENAME TO " + quote(s.To)); err != nil {
			return nil, err
		}
		if def.IsLog() {
			if err := exec("ALTER SEQUENCE " + c.seqName() + " RENAME TO " + quote(s.To+"__seq")); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(ctx, "UPDATE rookery.history SET collection = $3 WHERE plugin = $1 AND collection = $2", plugin, s.From, s.To); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, "UPDATE rookery.sequences SET collection = $3 WHERE plugin = $1 AND collection = $2", plugin, s.From, s.To); err != nil {
			return nil, err
		}
		def.Name = s.To
	case "dropCollection":
		if err := exec("DROP TABLE " + c.Table + " CASCADE"); err != nil {
			return nil, err
		}
		if def.IsLog() {
			if err := exec("DROP SEQUENCE IF EXISTS " + c.seqName()); err != nil {
				return nil, err
			}
		}
		for _, q := range []string{"DELETE FROM rookery.history WHERE plugin = $1 AND collection = $2",
			"DELETE FROM rookery.sequences WHERE plugin = $1 AND collection = $2"} {
			if _, err := tx.Exec(ctx, q, plugin, coll); err != nil {
				return nil, err
			}
		}
		defs = append(defs[:i], defs[i+1:]...)
	case "purgeTrash":
		if def.Trash {
			if err := exec("DELETE FROM " + c.Table + " WHERE deleted_at IS NOT NULL"); err != nil {
				return nil, err
			}
		}
		def.Trash = false
	}
	return defs, nil
}

// renameIn follows a field's rename in the options that name it.
func renameIn(d *CollectionDef, from, to string) {
	ren := func(s *string) {
		if *s == from {
			*s = to
		}
	}
	for _, set := range [][][]string{d.Indexes, d.Unique} {
		for _, idx := range set {
			for k := range idx {
				ren(&idx[k])
			}
		}
	}
	if e := d.Entity; e != nil {
		for _, s := range []*string{&e.Title, &e.Subtitle, &e.Icon, &e.Parent, &e.Private} {
			ren(s)
		}
	}
}

// dropFrom drops the indexes that name a dropped field.
func dropFrom(d *CollectionDef, name string) {
	keep := func(set [][]string) [][]string {
		var out [][]string
		for _, idx := range set {
			if !contains(idx, name) {
				out = append(out, idx)
			}
		}
		return out
	}
	d.Indexes, d.Unique = keep(d.Indexes), keep(d.Unique)
}

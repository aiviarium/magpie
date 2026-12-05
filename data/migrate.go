package data

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

// Step is a change to a plugin's collection that a new definition cannot
// make by growing: renameField (From, To), dropField (Field),
// renameCollection (Collection is the old name, To the new), dropCollection
// and purgeTrash. A plugin's migrateData asks for them during an upgrade
// (ExtHost.alter), before Install applies the new definition.
type Step struct {
	Op, Collection, From, To, Field string
}

// Alter makes one step on a plugin's collections, in a transaction of
// its own.
func (d *Data) Alter(ctx context.Context, plugin string, s Step) error {
	switch s.Op {
	case "renameField", "dropField", "renameCollection", "dropCollection", "purgeTrash":
	default:
		return fmt.Errorf("%q is not a change to a collection: renameField, dropField, renameCollection, dropCollection or purgeTrash: %w", s.Op, api.ErrInvalid)
	}
	if s.Op == "renameCollection" {
		s.From = s.Collection
	}
	err := dbtx.Begin(ctx, d.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockPlugin(ctx, tx, plugin); err != nil {
			return err
		}
		defs, err := loadStored(ctx, tx, plugin)
		if err != nil {
			return err
		}
		if defs, err = applyStep(ctx, tx, plugin, defs, s); err != nil {
			return fmt.Errorf("%s: %w", s.Op, err)
		}
		return saveStored(ctx, tx, plugin, defs)
	})
	if err != nil {
		return err
	}
	return d.reload(ctx)
}

func findDef(defs []CollectionDef, name string) int {
	for i := range defs {
		if defs[i].Name == name {
			return i
		}
	}
	return -1
}

func applyStep(ctx context.Context, tx pgx.Tx, plugin string, defs []CollectionDef, s Step) ([]CollectionDef, error) {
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
		name := s.Field
		j, err := fieldAt(name)
		if err != nil {
			return nil, err
		}
		if err := exec("ALTER TABLE " + c.Table + " DROP COLUMN " + quote(name) + " CASCADE"); err != nil {
			return nil, err
		}
		def.Fields = append(def.Fields[:j], def.Fields[j+1:]...)
		dropFrom(def, name)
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

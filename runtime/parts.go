package runtime

import (
	"context"
	"fmt"
	"github.com/aiviarium/rookery/platform/api/plugindef"

	"github.com/aiviarium/sparrow/go/schema"

	"github.com/aiviarium/rookery/platform/data"
	"github.com/aiviarium/rookery/platform/hooks"
	"github.com/aiviarium/rookery/platform/plugins"
	"github.com/aiviarium/rookery/platform/rawsql"
)

// DataPart installs a plugin's collections and migrations.
type DataPart struct{ Data *data.Data }

func (p DataPart) Install(ctx context.Context, in plugins.Installing) error {
	cols, err := Collections(in.Definition)
	if err != nil {
		return fmt.Errorf("plugin %s: %w", in.Plugin, err)
	}
	ms := make([]data.Migration, len(in.Migrations))
	for i, m := range in.Migrations {
		ms[i] = data.Migration{Version: m.Version, File: m.File, Body: m.Body}
	}
	return p.Data.Install(ctx, in.Plugin, data.Declarations{Collections: cols}, data.InstallOptions{Migrations: ms,
		Transform: func(ctx context.Context, _, step string) error { return in.Transform(ctx, "", step) }})
}

func (p DataPart) Uninstall(ctx context.Context, plugin string, purge bool) error {
	return p.Data.Uninstall(ctx, plugin, purge)
}

// SQLPart provisions a plugin's Postgres role, schema grants and SQL
// migrations, as its permissions sql and sql:direct say.
type SQLPart struct{ SQL *rawsql.SQL }

func (p SQLPart) Install(ctx context.Context, in plugins.Installing) error {
	return p.SQL.Provision(ctx, in.Plugin, rawsql.Database{SQL: in.Manifest.Allows("sql"), Direct: in.Manifest.Allows("sql:direct")})
}

func (p SQLPart) Uninstall(ctx context.Context, plugin string, _ bool) error {
	return p.SQL.Deprovision(ctx, plugin)
}

// HooksPart records a plugin's webhooks.
type HooksPart struct{ Hooks *hooks.Hooks }

func (p HooksPart) Install(ctx context.Context, in plugins.Installing) error {
	ds := make([]hooks.Declared, 0, len(in.Definition.Webhooks))
	for _, w := range in.Definition.Webhooks {
		v := w.Verify
		ds = append(ds, hooks.Declared{ID: w.Name, Job: w.Job, MaxBytes: int(w.MaxBytes), Verify: hooks.Verify{Scheme: v.Scheme,
			Algorithm: v.Algorithm, Header: v.Header, Prefix: v.Prefix, Encoding: v.Encoding, TimestampHeader: v.TimestampHeader,
			DeliveryHeader: v.DeliveryHeader, ToleranceSecs: uint32(v.ToleranceSecs)}})
	}
	return p.Hooks.Declare(ctx, in.Plugin, ds)
}

func (p HooksPart) Uninstall(ctx context.Context, plugin string, _ bool) error {
	return p.Hooks.Forget(ctx, plugin)
}

// Collections are a definition's collections as the platform's data
// keeps them: each row type's fields, with what rookery.data.*
// annotations say of them.
func Collections(d *plugindef.Definition) ([]data.CollectionDef, error) {
	var out []data.CollectionDef
	for _, c := range d.Collections {
		if d.Types == nil {
			return nil, fmt.Errorf("collection %s: the definition has no types", c.Name)
		}
		row := typeNamed(d.Types, c.Row)
		if row == nil || row.Kind != schema.KindStruct {
			return nil, fmt.Errorf("collection %s: its row %s is not a struct of the definition's types", c.Name, c.Row)
		}
		col := data.CollectionDef{Name: c.Name, Scope: data.Scope(c.Scope), History: c.History, Trash: c.Trash, Fields: []data.FieldDef{}}
		for _, f := range row.Fields {
			t := f.Type
			fd := data.FieldDef{Name: f.Name, Required: f.Flags&schema.FieldOptional == 0}
			if b, _ := plugindef.Annotation(f.Annotations, "rookery.data.search"); b == true {
				fd.Search = true
			}
			if b, _ := plugindef.Annotation(f.Annotations, "rookery.data.unique"); b == true {
				fd.Unique = true
			}
			if b, _ := plugindef.Annotation(f.Annotations, "rookery.data.index"); b == true {
				fd.Index = []byte("true")
			}
			fd.Label = plugindef.AnnotationText(f.Annotations, "rookery.ui.label")
			fd.Description = plugindef.AnnotationText(f.Annotations, "rookery.ui.help")
			kind, err := fieldType(d.Types, t)
			if err != nil {
				return nil, fmt.Errorf("collection %s: field %s: %w", c.Name, f.Name, err)
			}
			fd.Type = kind
			col.Fields = append(col.Fields, fd)
		}
		out = append(out, col)
	}
	return out, nil
}

func typeNamed(f *schema.Facet, name string) *schema.TypeDef {
	for i := range f.Types {
		if f.Types[i].Name == name {
			return &f.Types[i]
		}
	}
	return nil
}

// fieldType is the data type of a field of a row type.
func fieldType(f *schema.Facet, t schema.TypeRef) (string, error) {
	if t.Kind == schema.RefNamed {
		id := t.ID
		switch id {
		case schema.TypeString:
			return "text", nil
		case schema.TypeInt, schema.TypeUint:
			return "integer", nil
		case schema.TypeFloat64:
			return "number", nil
		case schema.TypeBool:
			return "boolean", nil
		case schema.TypeTimestamp:
			return "datetime", nil
		case schema.TypeBytes:
			return "bytes", nil
		}
		for _, td := range f.Types {
			if td.ID == id && td.Kind == schema.KindAlias {
				return fieldType(f, td.Target)
			}
		}
	}
	return "", fmt.Errorf("its type has no column a collection keeps: text, integers, numbers, booleans, times or bytes")
}

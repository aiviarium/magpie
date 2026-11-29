package runtime

import (
	"context"
	"fmt"

	"github.com/aiviarium/rookery/platform/api/plugindef"
	"github.com/aiviarium/sparrow/go/schema"

	"github.com/aiviarium/rookery/platform/connections"
	"github.com/aiviarium/rookery/platform/data"
	"github.com/aiviarium/rookery/platform/hooks"
	"github.com/aiviarium/rookery/platform/plugins"
	"github.com/aiviarium/rookery/platform/rawsql"
	"github.com/aiviarium/rookery/platform/schedules"
	"github.com/aiviarium/rookery/platform/settings"
)

// DataPart installs a plugin's collections and kinds of space. On an
// upgrade it runs the plugin's migrateData first, whose steps make the
// changes the new collections cannot make by growing.
type DataPart struct{ Data *data.Data }

func (p DataPart) Install(ctx context.Context, in plugins.Installing) error {
	cols, err := Collections(in.Definition)
	if err != nil {
		return fmt.Errorf("plugin %s: %w", in.Plugin, err)
	}
	if in.MigrateData != nil {
		if err := in.MigrateData(ctx); err != nil {
			return err
		}
	}
	kinds := make([]data.SpaceKindDef, 0, len(in.Definition.SpaceKinds))
	for _, k := range in.Definition.SpaceKinds {
		kinds = append(kinds, data.SpaceKindDef{ID: k.ID, Title: k.Label, Description: k.Description})
	}
	return p.Data.Install(ctx, in.Plugin, data.Declarations{Collections: cols, SpaceKinds: kinds})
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

// SettingsPart declares a plugin's settings.
type SettingsPart struct{ Settings *settings.Settings }

func (p SettingsPart) Install(ctx context.Context, in plugins.Installing) error {
	ds, err := SettingsOf(in.Plugin, in.Definition)
	if err != nil {
		return fmt.Errorf("plugin %s: %w", in.Plugin, err)
	}
	return p.Settings.Declare(ctx, in.Plugin, ds)
}

func (p SettingsPart) Uninstall(ctx context.Context, plugin string, purge bool) error {
	return p.Settings.Forget(ctx, plugin, purge)
}

// ConnectionsPart declares a plugin's types of connection.
type ConnectionsPart struct{ Connections *connections.Connections }

func (p ConnectionsPart) Install(ctx context.Context, in plugins.Installing) error {
	ts := make([]connections.Type, 0, len(in.Definition.Connections))
	for _, c := range in.Definition.Connections {
		t, err := connections.TypeOf(in.Plugin, in.Definition.Types, c.Name, c.Label, c.Config, c.Scopes, c.Testable)
		if err != nil {
			return fmt.Errorf("plugin %s: %w", in.Plugin, err)
		}
		ts = append(ts, t)
	}
	return p.Connections.Declare(ctx, in.Plugin, ts)
}

func (p ConnectionsPart) Uninstall(ctx context.Context, plugin string, purge bool) error {
	return p.Connections.Forget(ctx, plugin, purge)
}

// SchedulesPart makes a plugin's schedules.
type SchedulesPart struct{ Schedules *schedules.Schedules }

func (p SchedulesPart) Install(ctx context.Context, in plugins.Installing) error {
	ds := make([]schedules.Declared, 0, len(in.Definition.Schedules))
	for _, x := range in.Definition.Schedules {
		ds = append(ds, schedules.Declared{ID: x.Name, Job: x.Job, Cron: x.Cron, EverySecs: x.EverySecs, Timezone: x.Timezone,
			Missed: x.Missed, Params: x.Params, Enabled: x.Enabled})
	}
	return p.Schedules.Declare(ctx, in.Plugin, ds)
}

func (p SchedulesPart) Uninstall(ctx context.Context, plugin string, _ bool) error {
	return p.Schedules.Forget(ctx, plugin)
}

// SettingsOf are the settings of a definition: the fields of its
// settings struct, each <plugin>.<field>. A string field is text, a
// secret with rookery.ui.secret, an enum with rookery.ui.choices; bools,
// integers and floats are themselves; anything else is a JSON value.
func SettingsOf(plugin string, d *plugindef.Definition) ([]settings.Declaration, error) {
	if d.Settings == "" {
		return nil, nil
	}
	td, err := plugindef.Struct(d.Types, d.Settings)
	if err != nil {
		return nil, fmt.Errorf("its settings: %w", err)
	}
	var out []settings.Declaration
	for _, f := range td.Fields {
		if f.Removed() {
			continue
		}
		a := f.Annotations
		s := settings.Declaration{Namespace: plugin, Key: plugin + "." + f.Name, Title: plugindef.AnnotationText(a, "rookery.ui.label"),
			Description: plugindef.AnnotationText(a, "rookery.ui.help"), Category: plugindef.AnnotationText(a, "rookery.ui.group")}
		if s.Title == "" {
			s.Title = f.Name
		}
		if v, ok := plugindef.Annotation(a, "rookery.ui.default"); ok {
			s.Default = v
		}
		if l, ok := plugindef.Annotation(a, "rookery.settings.scopes"); ok {
			for _, x := range anyList(l) {
				s.Scopes = append(s.Scopes, settings.Scope(fmt.Sprint(x)))
			}
		}
		t := f.Type
		if t.Kind == schema.RefOptional {
			t = *t.Elem
		}
		s.Type = "json"
		if t.Kind == schema.RefNamed {
			switch t.ID {
			case schema.TypeString:
				s.Type = "string"
				if b, _ := plugindef.Annotation(a, "rookery.ui.secret"); b == true {
					s.Type = "secret"
				} else if l, ok := plugindef.Annotation(a, "rookery.ui.choices"); ok {
					if cs := anyList(l); len(cs) > 0 {
						s.Type = "enum"
						for _, c := range cs {
							s.Enum = append(s.Enum, fmt.Sprint(c))
						}
					}
				}
			case schema.TypeBool:
				s.Type = "boolean"
			case schema.TypeInt, schema.TypeUint:
				s.Type = "integer"
			case schema.TypeFloat32, schema.TypeFloat64:
				s.Type = "number"
			}
		}
		out = append(out, s)
	}
	return out, nil
}

func anyList(v any) []any {
	l, _ := v.([]any)
	return l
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
		row := plugindef.TypeNamed(d.Types, c.Row)
		if row == nil || row.Kind != schema.KindStruct {
			return nil, fmt.Errorf("collection %s: its row %s is not a struct of the definition's types", c.Name, c.Row)
		}
		col := data.CollectionDef{Name: c.Name, Scope: data.Scope(c.Scope), History: c.History, Trash: c.Trash, Fields: []data.FieldDef{}}
		if e := c.Entity; e != nil {
			col.Entity = &data.EntityDef{Scheme: e.Scheme, Title: e.Title, Subtitle: e.Subtitle, Icon: e.Icon, Parent: e.Parent}
		}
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

package plugindef

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/aiviarium/sparrow/go/cbor"
	"github.com/aiviarium/sparrow/go/schema"
	"github.com/aiviarium/sparrow/go/value"

	"github.com/aiviarium/rookery/interfaces"
	"github.com/aiviarium/rookery/interfaces/conform"
	"github.com/aiviarium/rookery/interfaces/conform/sval"
	"github.com/aiviarium/rookery/platform/api"
)

// Definition is what a plugin's plugin.ts evaluates to, as Go reads it:
// rookery.plugin@1 PluginDefinition. Encoded is the value as the sandbox
// encoded it, which Rookery stores and hands on.
type Definition struct {
	Features    []Feature
	Collections []CollectionDef
	Webhooks    []WebhookDef
	// Types is the facet document of the plugin's own types, or nil.
	Types    *schema.Facet
	Migrates bool
	// Settings names the struct of Types whose fields are the plugin's
	// settings, or is "".
	Settings    string
	Connections []ConnectionTypeDef
	Schedules   []ScheduleDef
	SpaceKinds  []SpaceKindDef
	// MigratesData is whether plugin.ts exports migrateData.
	MigratesData bool
	// Interfaces are the interface documents its services implement,
	// which the hub holds while the plugin is installed and enabled.
	Interfaces []InterfaceDoc

	Encoded []byte
}

// ConnectionTypeDef is a type of connection of a definition; Config
// names a struct of Definition.Types.
type ConnectionTypeDef struct {
	Name, Label, Config string
	Scopes              []string
	Testable            bool
}

// ScheduleDef is a schedule of a definition.
type ScheduleDef struct {
	Name, Job, Cron, Timezone, Missed string
	EverySecs                         uint64
	Params                            api.Values
	Enabled                           *bool
}

// SpaceKindDef is a kind of space of a definition.
type SpaceKindDef struct {
	ID, Label, Description string
}

// EntityDef makes a collection's rows entities.
type EntityDef struct {
	Scheme, Title, Subtitle, Icon, Parent string
}

// Feature is a host feature of a definition.
type Feature struct {
	ID          string
	Label       string
	Description string
	HostTypes   []string
	// Recommended are the host types it is on by default for, in a new
	// profile: some of HostTypes.
	Recommended []string
	Requires    []string
	Packages    []string
	Tasks       string
	Script      string
	Units       []string
	Guide       string
	// TerminalProfiles are YAML files in the plugin's folder the apply
	// installs in /etc/rookery/tui.d, for rookeryd's terminal trees.
	TerminalProfiles []string
	Offers           []Offer
	// Ports are the ports on the host's loopback its services listen on,
	// which Network.connect reaches.
	Ports []Port
	// Facet is the feature's facet document: the struct type Config and
	// the service Actions.
	Facet *schema.Facet
	// Service is the program rookeryd keeps running for it, or nil.
	Service *Service
}

// Offer is a provisioner type a feature offers.
type Offer struct {
	Type, Label, Description string
}

// Port is a port on the host's loopback a feature declares. Protocol is
// rdp, vnc, http or tcp.
type Port struct {
	Port                  uint64
	Name, Label, Protocol string
}

var (
	portName  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	protocols = map[string]bool{"rdp": true, "vnc": true, "http": true, "tcp": true}
)

// CollectionDef is a collection of a definition; Row names a struct of
// Definition.Types.
type CollectionDef struct {
	Name, Row, Scope string
	History, Trash   bool
	Entity           *EntityDef
}

// WebhookDef is a webhook of a definition.
type WebhookDef struct {
	Name, Job string
	Verify    WebhookVerify
	MaxBytes  uint64
}

// WebhookVerify is how a webhook checks a delivery, as hooks.Verify.
type WebhookVerify struct {
	Scheme, Algorithm, Header, Prefix, Encoding, TimestampHeader, DeliveryHeader string
	ToleranceSecs                                                                uint64
}

var (
	sandboxOnce  sync.Once
	sandboxTypes *sval.Types
	sandboxCodec *value.Codec
)

// SandboxTypes are the types of rookery.plugin, the sandbox's interface.
func SandboxTypes() (*sval.Types, *value.Codec) {
	sandboxOnce.Do(func() {
		f := conform.Facet(interfaces.Plugin, "rookery.plugin")
		f.ID = 16
		sandboxTypes = sval.New(f)
		c, err := value.New(f)
		if err != nil {
			panic(err)
		}
		sandboxCodec = c
	})
	return sandboxTypes, sandboxCodec
}

// TypeOf is a reference to a type of rookery.plugin by name.
func TypeOf(t *sval.Types, name string) schema.TypeRef {
	for _, td := range t.Facet().Types {
		if td.Name == name {
			return schema.Named(td.ID)
		}
	}
	panic("plugins: rookery.plugin has no type " + name)
}

var featureID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)

// DecodeDefinition reads an encoded definition and checks it.
func DecodeDefinition(b []byte) (*Definition, error) {
	t, c := SandboxTypes()
	v, err := c.Decode(TypeOf(t, "PluginDefinition"), b)
	if err != nil {
		return nil, fmt.Errorf("the definition: %v: %w", err, api.ErrInvalid)
	}
	d, err := definitionIn(t, v)
	if err != nil {
		return nil, fmt.Errorf("the definition: %v: %w", err, api.ErrInvalid)
	}
	d.Encoded = append([]byte(nil), b...)
	return d, nil
}

func strs(l []any) []string {
	out := make([]string, 0, len(l))
	for _, x := range l {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func definitionIn(t *sval.Types, v any) (*Definition, error) {
	m, err := t.Fields("PluginDefinition", v)
	if err != nil {
		return nil, err
	}
	d := &Definition{}
	d.Migrates, _ = m["migrates"].(bool)
	d.MigratesData, _ = m["migratesData"].(bool)
	d.Settings = sval.String(m, "settings")
	if b, ok := m["types"].([]byte); ok && len(b) > 0 {
		f, err := schema.DecodeFacet(b)
		if err != nil {
			return nil, fmt.Errorf("its types: %v", err)
		}
		d.Types = f
	}
	seen := map[string]bool{}
	for _, x := range sval.List(m, "features") {
		f, err := FeatureIn(t, x)
		if err != nil {
			return nil, err
		}
		if seen[f.ID] {
			return nil, fmt.Errorf("two features are named %s", f.ID)
		}
		seen[f.ID] = true
		d.Features = append(d.Features, f)
	}
	for _, x := range sval.List(m, "collections") {
		cm, err := t.Fields("CollectionDefinition", x)
		if err != nil {
			return nil, err
		}
		col := CollectionDef{Name: sval.String(cm, "name"), Row: sval.String(cm, "row"), Scope: t.EnumName(cm["scope"])}
		col.History, _ = cm["history"].(bool)
		col.Trash, _ = cm["trash"].(bool)
		if cm["entity"] != nil {
			em, err := t.Fields("EntityDefinition", cm["entity"])
			if err != nil {
				return nil, err
			}
			col.Entity = &EntityDef{Scheme: sval.String(em, "scheme"), Title: sval.String(em, "title"), Subtitle: sval.String(em, "subtitle"),
				Icon: sval.String(em, "icon"), Parent: sval.String(em, "parent")}
		}
		d.Collections = append(d.Collections, col)
	}
	for _, x := range sval.List(m, "connections") {
		cm, err := t.Fields("ConnectionTypeDefinition", x)
		if err != nil {
			return nil, err
		}
		c := ConnectionTypeDef{Name: sval.String(cm, "name"), Label: sval.String(cm, "label"), Config: sval.String(cm, "config"),
			Scopes: strs(sval.List(cm, "scopes"))}
		c.Testable, _ = cm["testable"].(bool)
		d.Connections = append(d.Connections, c)
	}
	for _, x := range sval.List(m, "schedules") {
		sm, err := t.Fields("ScheduleDefinition", x)
		if err != nil {
			return nil, err
		}
		params, err := sval.ValuesIn(t, sm["params"])
		if err != nil {
			return nil, fmt.Errorf("schedule %s: %v", sval.String(sm, "name"), err)
		}
		sd := ScheduleDef{Name: sval.String(sm, "name"), Job: sval.String(sm, "job"), Cron: sval.String(sm, "cron"),
			Timezone: sval.String(sm, "timezone"), Missed: sval.String(sm, "missed"), EverySecs: sval.Uint(sm, "everySecs"), Params: params}
		if b, ok := sm["enabled"].(bool); ok {
			sd.Enabled = &b
		}
		d.Schedules = append(d.Schedules, sd)
	}
	if d.Interfaces, err = interfacesIn(t, sval.List(m, "interfaces")); err != nil {
		return nil, err
	}
	for _, x := range sval.List(m, "spaceKinds") {
		km, err := t.Fields("SpaceKindDefinition", x)
		if err != nil {
			return nil, err
		}
		d.SpaceKinds = append(d.SpaceKinds, SpaceKindDef{ID: sval.String(km, "id"), Label: sval.String(km, "label"), Description: sval.String(km, "description")})
	}
	for _, x := range sval.List(m, "webhooks") {
		wm, err := t.Fields("WebhookDefinition", x)
		if err != nil {
			return nil, err
		}
		vm, err := t.Fields("WebhookVerify", wm["verify"])
		if err != nil {
			return nil, err
		}
		d.Webhooks = append(d.Webhooks, WebhookDef{Name: sval.String(wm, "name"), Job: sval.String(wm, "job"), MaxBytes: sval.Uint(wm, "maxBytes"),
			Verify: WebhookVerify{Scheme: sval.String(vm, "scheme"), Algorithm: sval.String(vm, "algorithm"), Header: sval.String(vm, "header"),
				Prefix: sval.String(vm, "prefix"), Encoding: sval.String(vm, "encoding"), TimestampHeader: sval.String(vm, "timestampHeader"),
				DeliveryHeader: sval.String(vm, "deliveryHeader"), ToleranceSecs: sval.Uint(vm, "toleranceSecs")}})
	}
	return d, nil
}

// FeatureIn reads a FeatureDefinition value of a facet that has
// rookery.plugin@1's library types, such as rookery.host@1's, and checks it.
func FeatureIn(t *sval.Types, v any) (Feature, error) {
	fm, err := t.Fields("FeatureDefinition", v)
	if err != nil {
		return Feature{}, err
	}
	f := Feature{ID: sval.String(fm, "id"), Label: sval.String(fm, "label"), Description: sval.String(fm, "description"),
		Requires: strs(sval.List(fm, "requires")), Packages: strs(sval.List(fm, "packages")), Tasks: sval.String(fm, "tasks"),
		Script: sval.String(fm, "script"), Units: strs(sval.List(fm, "units")), Guide: sval.String(fm, "guide"),
		TerminalProfiles: strs(sval.List(fm, "terminalProfiles"))}
	for _, p := range f.TerminalProfiles {
		if p == "" || filepath.IsAbs(p) || strings.HasPrefix(filepath.Clean(p), "..") || !strings.HasSuffix(p, ".yaml") {
			return Feature{}, fmt.Errorf("feature %s: the terminal profile %q is a .yaml file in the plugin's folder", f.ID, p)
		}
	}
	if !featureID.MatchString(f.ID) {
		return Feature{}, fmt.Errorf("the feature id %q is not lowercase letters, digits, - and _", f.ID)
	}
	for _, h := range sval.List(fm, "hostTypes") {
		f.HostTypes = append(f.HostTypes, t.EnumName(h))
	}
	for _, h := range sval.List(fm, "recommended") {
		r := t.EnumName(h)
		if !slices.Contains(f.HostTypes, r) {
			return Feature{}, fmt.Errorf("feature %s: it is recommended for a %s, which is not one of its host types", f.ID, r)
		}
		f.Recommended = append(f.Recommended, r)
	}
	for _, o := range sval.List(fm, "offers") {
		om, err := t.Fields("Offer", o)
		if err != nil {
			return Feature{}, err
		}
		f.Offers = append(f.Offers, Offer{Type: sval.String(om, "type"), Label: sval.String(om, "label"), Description: sval.String(om, "description")})
	}
	names := map[string]bool{}
	for _, x := range sval.List(fm, "ports") {
		pm, err := t.Fields("PortDefinition", x)
		if err != nil {
			return Feature{}, err
		}
		p := Port{Port: sval.Uint(pm, "port"), Name: sval.String(pm, "name"), Label: sval.String(pm, "label"), Protocol: sval.String(pm, "protocol")}
		if p.Protocol == "" {
			p.Protocol = "tcp"
		}
		switch {
		case p.Port < 1 || p.Port > 65535:
			return Feature{}, fmt.Errorf("feature %s: the port %d is not from 1 to 65535", f.ID, p.Port)
		case !portName.MatchString(p.Name):
			return Feature{}, fmt.Errorf("feature %s: the port name %q is not lowercase letters, digits and -", f.ID, p.Name)
		case names[p.Name]:
			return Feature{}, fmt.Errorf("feature %s: two ports are named %s", f.ID, p.Name)
		case !protocols[p.Protocol]:
			return Feature{}, fmt.Errorf("feature %s: the port %s speaks %q, not rdp, vnc, http or tcp", f.ID, p.Name, p.Protocol)
		}
		names[p.Name] = true
		f.Ports = append(f.Ports, p)
	}
	b, _ := fm["facet"].([]byte)
	fac, err := schema.DecodeFacet(b)
	if err != nil {
		return Feature{}, fmt.Errorf("feature %s: its facet: %v", f.ID, err)
	}
	f.Facet = fac
	if ConfigType(fac) == nil {
		return Feature{}, fmt.Errorf("feature %s: its facet has no struct Config", f.ID)
	}
	if f.Service, err = serviceIn(t, f.ID, fm["service"]); err != nil {
		return Feature{}, err
	}
	return f, nil
}

// Value is the feature as a FeatureDefinition value of a facet that has
// rookery.plugin@1's library types.
func (f Feature) Value(t *sval.Types) (value.Struct, error) {
	fb, err := f.Facet.Encode()
	if err != nil {
		return nil, fmt.Errorf("feature %s: %w", f.ID, err)
	}
	types := []any{}
	for _, h := range f.HostTypes {
		types = append(types, t.Enum("HostType."+h))
	}
	offers := []any{}
	for _, o := range f.Offers {
		om := map[string]any{"type": o.Type, "label": o.Label}
		if o.Description != "" {
			om["description"] = o.Description
		}
		offers = append(offers, t.MustStruct("Offer", om))
	}
	fm := map[string]any{"id": f.ID, "label": f.Label, "hostTypes": types, "requires": anys(f.Requires),
		"packages": anys(f.Packages), "units": anys(f.Units), "offers": offers, "facet": fb}
	if len(f.Recommended) > 0 {
		rs := []any{}
		for _, h := range f.Recommended {
			rs = append(rs, t.Enum("HostType."+h))
		}
		fm["recommended"] = rs
	}
	if len(f.Ports) > 0 {
		ports := []any{}
		for _, p := range f.Ports {
			pm := map[string]any{"port": p.Port, "name": p.Name, "label": p.Label}
			if p.Protocol != "" {
				pm["protocol"] = p.Protocol
			}
			ports = append(ports, t.MustStruct("PortDefinition", pm))
		}
		fm["ports"] = ports
	}
	for k, v := range map[string]string{"description": f.Description, "tasks": f.Tasks, "script": f.Script, "guide": f.Guide} {
		if v != "" {
			fm[k] = v
		}
	}
	if f.Service != nil {
		sv, err := f.Service.value(t)
		if err != nil {
			return nil, fmt.Errorf("feature %s: %w", f.ID, err)
		}
		fm["service"] = sv
	}
	if len(f.TerminalProfiles) > 0 {
		ps := []any{}
		for _, p := range f.TerminalProfiles {
			ps = append(ps, p)
		}
		fm["terminalProfiles"] = ps
	}
	return t.Struct("FeatureDefinition", fm)
}

// Value is the definition as a value of rookery.plugin's (and
// rookery.plugins's) PluginDefinition, for a facet's output.
func (d *Definition) Value() (any, error) {
	t, c := SandboxTypes()
	return c.Decode(TypeOf(t, "PluginDefinition"), d.Encoded)
}

// Feature finds a feature by id.
func (d *Definition) Feature(id string) (Feature, bool) {
	for _, f := range d.Features {
		if f.ID == id {
			return f, true
		}
	}
	return Feature{}, false
}

// ConfigType is the struct Config of a feature's facet, or nil.
func ConfigType(f *schema.Facet) *schema.TypeDef {
	for i := range f.Types {
		if f.Types[i].Name == "Config" && f.Types[i].Kind == schema.KindStruct {
			return &f.Types[i]
		}
	}
	return nil
}

// Actions are the methods of a feature's service Actions.
func (f Feature) Actions() []schema.Method {
	for _, s := range f.Facet.Services {
		if s.Name == "Actions" {
			return s.Methods
		}
	}
	return nil
}

// Annotation reads a CBOR annotation as a Go value (text, bool, numbers,
// lists, maps); ok is false when it is absent or does not decode.
func Annotation(a schema.Annotations, key string) (any, bool) {
	raw, ok := a[key]
	if !ok {
		return nil, false
	}
	v, err := cbor.Decode(raw, cbor.Options{})
	if err != nil {
		return nil, false
	}
	return plain(v), true
}

// plain turns a CBOR tree into the values a profile holds: int64 for
// integers, []any and map[string]any.
func plain(v any) any {
	switch x := v.(type) {
	case uint64:
		if x <= 1<<63-1 {
			return int64(x)
		}
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = plain(e)
		}
		return out
	case cbor.Map:
		out := map[string]any{}
		for _, p := range x {
			if k, ok := p.Key.(string); ok {
				out[k] = plain(p.Value)
			}
		}
		return out
	}
	return v
}

// AnnotationText is a text annotation, or "".
func AnnotationText(a schema.Annotations, key string) string {
	v, _ := Annotation(a, key)
	s, _ := v.(string)
	return s
}

// Provisioners are the provisioner types the features offer, as
// plugin/type, sorted.
func (d *Definition) Provisioners(plugin string) []string {
	var out []string
	for _, f := range d.Features {
		for _, o := range f.Offers {
			out = append(out, plugin+"/"+o.Type)
		}
	}
	sort.Strings(out)
	return out
}

// Encode encodes a definition written in Go, such as a fake's, and sets
// Encoded.
func (d *Definition) Encode() ([]byte, error) {
	t, c := SandboxTypes()
	features := []any{}
	for _, f := range d.Features {
		fs, err := f.Value(t)
		if err != nil {
			return nil, err
		}
		features = append(features, fs)
	}
	cols := []any{}
	for _, col := range d.Collections {
		cm := map[string]any{"name": col.Name, "row": col.Row,
			"scope": t.Enum("CollectionScope." + col.Scope), "history": col.History, "trash": col.Trash}
		if e := col.Entity; e != nil {
			em := map[string]any{"scheme": e.Scheme, "title": e.Title}
			for k, v := range map[string]string{"subtitle": e.Subtitle, "icon": e.Icon, "parent": e.Parent} {
				if v != "" {
					em[k] = v
				}
			}
			cm["entity"] = t.MustStruct("EntityDefinition", em)
		}
		cols = append(cols, t.MustStruct("CollectionDefinition", cm))
	}
	conns := []any{}
	for _, c := range d.Connections {
		conns = append(conns, t.MustStruct("ConnectionTypeDefinition", map[string]any{"name": c.Name, "label": c.Label, "config": c.Config,
			"scopes": anys(c.Scopes), "testable": c.Testable}))
	}
	scheds := []any{}
	for _, x := range d.Schedules {
		sm := map[string]any{"name": x.Name, "job": x.Job, "params": sval.ValuesOut(t, x.Params)}
		for k, v := range map[string]string{"cron": x.Cron, "timezone": x.Timezone, "missed": x.Missed} {
			if v != "" {
				sm[k] = v
			}
		}
		if x.EverySecs > 0 {
			sm["everySecs"] = x.EverySecs
		}
		if x.Enabled != nil {
			sm["enabled"] = *x.Enabled
		}
		scheds = append(scheds, t.MustStruct("ScheduleDefinition", sm))
	}
	kinds := []any{}
	for _, k := range d.SpaceKinds {
		km := map[string]any{"id": k.ID, "label": k.Label}
		if k.Description != "" {
			km["description"] = k.Description
		}
		kinds = append(kinds, t.MustStruct("SpaceKindDefinition", km))
	}
	hooks := []any{}
	for _, w := range d.Webhooks {
		v := w.Verify
		vm := map[string]any{"scheme": v.Scheme}
		for k, s := range map[string]string{"algorithm": v.Algorithm, "header": v.Header, "prefix": v.Prefix, "encoding": v.Encoding,
			"timestampHeader": v.TimestampHeader, "deliveryHeader": v.DeliveryHeader} {
			if s != "" {
				vm[k] = s
			}
		}
		if v.ToleranceSecs > 0 {
			vm["toleranceSecs"] = v.ToleranceSecs
		}
		wm := map[string]any{"name": w.Name, "job": w.Job, "verify": t.MustStruct("WebhookVerify", vm)}
		if w.MaxBytes > 0 {
			wm["maxBytes"] = w.MaxBytes
		}
		hooks = append(hooks, t.MustStruct("WebhookDefinition", wm))
	}
	m := map[string]any{"features": features, "collections": cols, "webhooks": hooks, "migrates": d.Migrates,
		"connections": conns, "schedules": scheds, "spaceKinds": kinds, "migratesData": d.MigratesData}
	if d.Settings != "" {
		m["settings"] = d.Settings
	}
	if d.Types != nil {
		b, err := d.Types.Encode()
		if err != nil {
			return nil, err
		}
		m["types"] = b
	}
	if len(d.Interfaces) > 0 {
		docs := []any{}
		for _, i := range d.Interfaces {
			docs = append(docs, t.MustStruct("InterfaceDocument", map[string]any{"file": i.File, "document": i.Document}))
		}
		m["interfaces"] = docs
	}
	v, err := t.Struct("PluginDefinition", m)
	if err != nil {
		return nil, err
	}
	b, err := c.Encode(TypeOf(t, "PluginDefinition"), v)
	if err != nil {
		return nil, err
	}
	d.Encoded = b
	return b, nil
}

func anys(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// ConfigField is a field of a feature's Config with rookery.ui.label and,
// unless def is nil, rookery.ui.default, for definitions written in Go.
func ConfigField(name string, t schema.TypeRef, label string, def any) schema.Field {
	a := schema.Annotations{"rookery.ui.label": cbor.AppendText(nil, label)}
	if def != nil {
		b, err := cbor.AppendValue(nil, def)
		if err != nil {
			panic(err)
		}
		a["rookery.ui.default"] = b
	}
	return schema.Field{Name: name, Type: t, Annotations: a}
}

// FeatureFacet is a feature's facet with Config of the fields and no
// actions, for definitions written in Go.
func FeatureFacet(name, version string, fields ...schema.Field) *schema.Facet {
	for i := range fields {
		fields[i].Tag = uint64(i)
	}
	return &schema.Facet{Name: name, Version: version,
		Types: []schema.TypeDef{{ID: 128, Kind: schema.KindStruct, Name: "Config", Fields: fields, Annotations: schema.Annotations{}}}}
}

// DefinitionOf reads a PluginDefinition value, such as a field of
// rookery.plugins's PluginInfo or PluginReview, which share its types.
func DefinitionOf(v any) (*Definition, error) {
	t, c := SandboxTypes()
	b, err := c.Encode(TypeOf(t, "PluginDefinition"), v)
	if err != nil {
		return nil, err
	}
	return DecodeDefinition(b)
}

// EncodeFeature encodes a feature as rookery.plugin's FeatureDefinition.
func EncodeFeature(f Feature) ([]byte, error) {
	t, c := SandboxTypes()
	v, err := f.Value(t)
	if err != nil {
		return nil, err
	}
	return c.Encode(TypeOf(t, "FeatureDefinition"), v)
}

// DecodeFeature reads a feature EncodeFeature encoded.
func DecodeFeature(b []byte) (Feature, error) {
	t, c := SandboxTypes()
	v, err := c.Decode(TypeOf(t, "FeatureDefinition"), b)
	if err != nil {
		return Feature{}, err
	}
	return FeatureIn(t, v)
}

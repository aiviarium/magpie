// Package settings keeps the settings apps and Magpie declare. A
// value is set at a layer: the namespace's changed default, the
// installation (global), a space, a person (user), or a person in one
// space (member). A read resolves through a chain of layers from the
// weakest: default, global, each space from the
// outermost to the one read in, the person, the person in that space. A
// value covers the ones before it, and a locked value (default, global
// or space) ends the chain, so a project can fix what its people
// would otherwise choose themselves. Secret settings are sealed at rest
// and their values never leave through Get or List; SecretValue reads one
// for the platform's own use, such as handing it to the app that
// declares it.
//
// The server's config can add two layers no one edits in the app: values
// of the deployment (Options.Deployment), just above the defaults, and
// fixed values (Options.Fixed), which hold over every layer. They live in
// memory and are never written to the table.
//
// Who may set what is the facet's to decide (platform/facets). This
// package keeps the declarations and the values.
package settings

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/magpie/api"
	"github.com/aiviarium/magpie/internal/dbtx"
	"github.com/aiviarium/magpie/internal/dyn"
	"github.com/aiviarium/magpie/seal"
)

// Scope is where a value is set.
type Scope string

// Scopes, from the weakest to the strongest.
const (
	ScopeDefault Scope = "default"
	ScopeGlobal  Scope = "global"
	ScopeSpace   Scope = "space"
	ScopeUser    Scope = "user"
	ScopeMember  Scope = "member"
	// ScopeDeployment and ScopeFixed are the server config's layers, read
	// only: its defaults, and the values it fixes for everyone.
	ScopeDeployment Scope = "deployment"
	ScopeFixed      Scope = "fixed"
)

// fromConfig reports whether s is one of the server config's layers.
func (s Scope) fromConfig() bool { return s == ScopeDeployment || s == ScopeFixed }

// Valid reports whether s is a scope.
func (s Scope) Valid() bool {
	switch s {
	case ScopeDefault, ScopeGlobal, ScopeSpace, ScopeUser, ScopeMember:
		return true
	}
	return false
}

// Lockable reports whether a value at s may be locked.
func (s Scope) Lockable() bool {
	return s == ScopeDefault || s == ScopeGlobal || s == ScopeSpace
}

// unlisted are the scopes a declaration that lists none may be set at.
var unlisted = []Scope{ScopeGlobal, ScopeSpace, ScopeUser, ScopeMember}

// Types a setting may have, as manifests name them.
var Types = []string{"string", "number", "integer", "boolean", "enum", "text", "secret", "json"}

// Magpie are Magpie's own settings, of namespace magpie.
var Magpie = []Declaration{
	{Namespace: "magpie", Key: NameKey, Title: "Name", Type: "string", Scopes: []Scope{ScopeGlobal}, Category: "Server",
		Description: "What Sparrow calls this hub in place of \"Sparrow\"."},
	{Namespace: "magpie", Key: "magpie.timezone", Title: "Time zone", Type: "string", Category: "Region",
		Description: "An IANA time zone, such as Europe/Berlin, for times shown and things scheduled. Empty: the device's."},
	{Namespace: "magpie", Key: "magpie.locale", Title: "Language and region", Type: "string", Category: "Region",
		Description: "A language tag, such as en-GB or de-DE, for dates and numbers. Empty: the device's."},
	{Namespace: "magpie", Key: "magpie.weekStart", Title: "First day of the week", Type: "enum", Category: "Region",
		Enum: []string{"monday", "sunday", "saturday"}, Default: "monday"},
}

// ClientPrefix starts the keys, in namespace magpie, under which clients
// keep their own values, such as how a person arranged an app: opaque
// JSON under keys a client picks, such as client.<app>.<key>. Magpie
// declares none of them and doesn't read the values. They are set at
// user, space and member scope, resolve as any setting does, and aren't
// listed with the declared settings.
const ClientPrefix = "client."

// ClientMaxBytes is the most a client's value may take, as JSON.
const ClientMaxBytes = 64 << 10

// clientKeyMax is the longest key under ClientPrefix.
const clientKeyMax = 200

// ClientDeclaration is what a key under ClientPrefix is: JSON at user,
// space and member scope. The key is client.<name>.<name>..., each name
// letters, digits, - and _.
func ClientDeclaration(key string) (Declaration, error) {
	rest, ok := strings.CutPrefix(key, ClientPrefix)
	names := strings.Split(rest, ".")
	if !ok || len(key) > clientKeyMax || len(names) < 2 {
		return Declaration{}, fmt.Errorf("%w: a client's key is client.<app>.<name>, at most %d characters", api.ErrInvalid, clientKeyMax)
	}
	for _, n := range names {
		if n == "" || strings.TrimFunc(n, func(r rune) bool {
			return r < 0x80 && (r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
		}) != "" {
			return Declaration{}, fmt.Errorf("%w: %q: the names of a client's key are letters, digits, - and _", api.ErrInvalid, key)
		}
	}
	return Declaration{Namespace: "magpie", Key: key, Title: key, Type: "json", Scopes: []Scope{ScopeUser, ScopeSpace, ScopeMember},
		Description: "A client's own value.", client: true}, nil
}

// clientKey reports whether a key is a client's.
func clientKey(namespace, key string) bool {
	return namespace == "magpie" && strings.HasPrefix(key, ClientPrefix)
}

// NameKey is the setting that names the hub in Sparrow's UI.
const NameKey = "magpie.name"

// Declaration is what a setting is.
type Declaration struct {
	Namespace   string    `json:"namespace"`
	Key         string    `json:"key"`
	Title       string    `json:"title"`
	Description string    `json:"description,omitempty"`
	Type        string    `json:"type"`
	Default     api.Value `json:"default,omitempty"`
	Enum        []string  `json:"enum,omitempty"`
	// Scopes are where it may be set besides default; empty is global,
	// space, user and member.
	Scopes   []Scope  `json:"scopes,omitempty"`
	Category string   `json:"category,omitempty"`
	Unit     string   `json:"unit,omitempty"`
	Minimum  *float64 `json:"minimum,omitempty"`
	Maximum  *float64 `json:"maximum,omitempty"`
	// client: a client's value (ClientDeclaration), at its scopes alone,
	// with no default and of at most ClientMaxBytes.
	client bool
}

// Client reports whether the setting is a client's own (ClientPrefix).
func (d Declaration) Client() bool { return d.client }

// Secret reports whether the setting's values are secret.
func (d Declaration) Secret() bool { return d.Type == "secret" }

// Allows reports whether a value may be set at a scope. The default may
// always be changed.
func (d Declaration) Allows(s Scope) bool {
	if (s == ScopeDefault || s.fromConfig()) && !d.client {
		return true
	}
	if len(d.Scopes) == 0 {
		return slices.Contains(unlisted, s)
	}
	return slices.Contains(d.Scopes, s)
}

// Check checks a value against the declaration.
func (d Declaration) Check(v api.Value) error {
	bad := func(f string, a ...any) error {
		return fmt.Errorf("%w: %s %s", api.ErrInvalid, d.Key, fmt.Sprintf(f, a...))
	}
	switch d.Type {
	case "string", "text", "secret":
		if _, ok := v.(string); !ok {
			return bad("is text")
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return bad("is true or false")
		}
	case "number", "integer":
		f, ok := number(v)
		if !ok {
			return bad("is a number")
		}
		if d.Type == "integer" && f != math.Trunc(f) {
			return bad("is a whole number")
		}
		if d.Minimum != nil && f < *d.Minimum {
			return bad("is at least %v", *d.Minimum)
		}
		if d.Maximum != nil && f > *d.Maximum {
			return bad("is at most %v", *d.Maximum)
		}
	case "enum":
		s, ok := v.(string)
		if !ok || !slices.Contains(d.Enum, s) {
			return bad("is one of %s", strings.Join(d.Enum, ", "))
		}
	case "json":
		b, err := dyn.Marshal(v)
		if err != nil {
			return bad("is a JSON value")
		}
		if d.client && len(b) > ClientMaxBytes {
			return bad("takes %d bytes; a client's value takes at most %d", len(b), ClientMaxBytes)
		}
	default:
		return bad("has a type this server does not know, %q", d.Type)
	}
	return nil
}

// Target is where a read happens: who asks (or "" for no one's own
// values) and the space they are in (nil: none). The
// chain of layers it resolves through is built from it (Chain).
type Target struct {
	Principal string    // user:<sub>, or "" for no one's own values
	Space     *[16]byte // nil: no space's values
}

// At names one layer: its scope, and the space or person it is for.
type At struct {
	Scope     Scope
	Space     [16]byte // for ScopeSpace and ScopeMember
	Principal string   // for ScopeUser and ScopeMember
}

// Subject is the layer's subject as stored: ” for default and global.
func (a At) Subject() string {
	switch a.Scope {
	case ScopeSpace:
		return "space:" + hex.EncodeToString(a.Space[:])
	case ScopeUser:
		return a.Principal
	case ScopeMember:
		return a.Principal + "@space:" + hex.EncodeToString(a.Space[:])
	}
	return ""
}

func (a At) key() string { return string(a.Scope) + "|" + a.Subject() }

// Layer is one place in a chain and what is set there.
type Layer struct {
	At     At
	Set    bool
	Value  api.Value // nil when not set or secret
	Locked bool
}

// Resolved is a setting as it resolves for a target.
type Resolved struct {
	Declaration Declaration
	// Value is the value, nil when there is none or it is secret.
	Value api.Value
	// From is where it came from: a scope, or "" when there is no value.
	From Scope
	// FromAt is the layer it came from, when From is not "".
	FromAt At
	// Locked: a layer before the one the caller would write fixed it.
	Locked bool
	// Layers are every layer of the chain the declaration allows, from
	// the weakest; the declared default is not one.
	Layers []Layer
}

// Options configure Settings.
type Options struct {
	Pool *pgxpool.Pool
	Key  *seal.Key
	// Builtin are Magpie's own declarations, of namespace magpie.
	Builtin []Declaration
	// Deployment and Fixed are the server config's values by key, such as
	// "magpie.timezone", as JSON: its defaults, which every other layer
	// covers, and the values it fixes, which cover every other layer. A
	// value that does not fit its declaration is left out, with a warning.
	Deployment, Fixed map[string]json.RawMessage
	Log               *slog.Logger
}

// Settings are the declared settings and their values.
type Settings struct {
	o   Options
	log *slog.Logger

	mu      sync.Mutex
	builtin map[string]map[string]Declaration
	// config are the server config's values by scope and key, as JSON.
	config map[Scope]map[string][]byte
	warned sync.Map // the config values that did not fit, warned about once
}

// New makes Settings.
func New(o Options) (*Settings, error) {
	if o.Pool == nil || o.Key == nil {
		return nil, errors.New("settings: a pool and a sealing key are required")
	}
	s := &Settings{o: o, log: o.Log, builtin: map[string]map[string]Declaration{}, config: map[Scope]map[string][]byte{}}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	for sc, vs := range map[Scope]map[string]json.RawMessage{ScopeDeployment: o.Deployment, ScopeFixed: o.Fixed} {
		s.config[sc] = map[string][]byte{}
		for k, raw := range vs {
			if i := strings.IndexByte(k, '.'); i <= 0 || i == len(k)-1 {
				return nil, fmt.Errorf("settings: the server config's %s value %q is not named <namespace>.<name>", sc, k)
			}
			v, err := dyn.Unmarshal(raw)
			if err != nil {
				return nil, fmt.Errorf("settings: the server config's %s value %s: %w", sc, k, err)
			}
			if s.config[sc][k], err = dyn.Marshal(v); err != nil {
				return nil, fmt.Errorf("settings: the server config's %s value %s: %w", sc, k, err)
			}
		}
	}
	for _, d := range o.Builtin {
		if err := validDecl(d); err != nil {
			return nil, err
		}
		if s.builtin[d.Namespace] == nil {
			s.builtin[d.Namespace] = map[string]Declaration{}
		}
		s.builtin[d.Namespace][d.Key] = d
	}
	return s, nil
}

func validDecl(d Declaration) error {
	if d.Namespace == "" || d.Key == "" || d.Title == "" {
		return fmt.Errorf("%w: a setting has a namespace, a key and a title", api.ErrInvalid)
	}
	if clientKey(d.Namespace, d.Key) {
		return fmt.Errorf("%w: %s is a client's key, which is not declared", api.ErrInvalid, d.Key)
	}
	if !slices.Contains(Types, d.Type) {
		return fmt.Errorf("%w: setting %s has an unknown type %q", api.ErrInvalid, d.Key, d.Type)
	}
	if d.Type == "enum" && len(d.Enum) == 0 {
		return fmt.Errorf("%w: enum setting %s lists no values", api.ErrInvalid, d.Key)
	}
	for _, sc := range d.Scopes {
		if !sc.Valid() || sc == ScopeDefault {
			return fmt.Errorf("%w: setting %s has an unknown scope %q", api.ErrInvalid, d.Key, sc)
		}
	}
	if d.Default != nil {
		if err := d.Check(d.Default); err != nil {
			return fmt.Errorf("%w (its default)", err)
		}
	}
	return nil
}

// number is a numeric value as a float64.
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// Declare replaces what an app declares with ds, its definition's
// settings (runtime.SettingsOf). Each key is <app>.<name>. Values of
// settings it no longer declares are kept, so declaring them again
// brings them back.
func (s *Settings) Declare(ctx context.Context, app string, ds []Declaration) error {
	if err := CheckDeclarations(app, ds); err != nil {
		return err
	}
	return dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM magpie.setting_decls WHERE namespace = $1", app); err != nil {
			return err
		}
		for _, d := range ds {
			d.Namespace = app
			b, err := json.Marshal(d)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO magpie.setting_decls (namespace, key, decl) VALUES ($1, $2, $3)", app, d.Key, b); err != nil {
				return err
			}
		}
		return nil
	})
}

// CheckDeclarations checks what an app would declare, as Declare does
// before it writes anything.
func CheckDeclarations(app string, ds []Declaration) error {
	seen := map[string]bool{}
	for i := range ds {
		d := &ds[i]
		d.Namespace = app
		if !strings.HasPrefix(d.Key, app+".") || len(d.Key) == len(app)+1 {
			return fmt.Errorf("%w: setting %q of %s is not named %s.<name>", api.ErrInvalid, d.Key, app, app)
		}
		if seen[d.Key] {
			return fmt.Errorf("%w: setting %s is declared twice", api.ErrInvalid, d.Key)
		}
		seen[d.Key] = true
		if err := validDecl(*d); err != nil {
			return err
		}
	}
	return nil
}

// Forget removes an app's declarations, as when it is uninstalled. With
// purge, its values go too.
func (s *Settings) Forget(ctx context.Context, app string, purge bool) error {
	if _, err := dbtx.On(ctx, s.o.Pool).Exec(ctx, "DELETE FROM magpie.setting_decls WHERE namespace = $1", app); err != nil {
		return err
	}
	if purge {
		_, err := dbtx.On(ctx, s.o.Pool).Exec(ctx, "DELETE FROM magpie.setting_values WHERE namespace = $1", app)
		return err
	}
	return nil
}

// Declarations returns a namespace's declarations by key; ErrNotFound when
// it declares none.
func (s *Settings) Declarations(ctx context.Context, namespace string) ([]Declaration, error) {
	s.mu.Lock()
	b := s.builtin[namespace]
	s.mu.Unlock()
	var out []Declaration
	for _, d := range b {
		out = append(out, d)
	}
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, "SELECT decl FROM magpie.setting_decls WHERE namespace = $1", namespace)
	if err != nil {
		return nil, err
	}
	raws, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return nil, err
	}
	for _, raw := range raws {
		d, err := decodeDecl(raw)
		if err != nil {
			return nil, fmt.Errorf("settings: a stored declaration of %s: %w", namespace, err)
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %s declares no settings", api.ErrNotFound, namespace)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// decodeDecl reads one declaration written as JSON, with its default as
// the value types settings use.
func decodeDecl(raw []byte) (Declaration, error) {
	var d Declaration
	if err := json.Unmarshal(raw, &d); err != nil {
		return d, err
	}
	if d.Default != nil {
		v, err := dyn.Unmarshal(mustJSON(d.Default))
		if err != nil {
			return d, err
		}
		d.Default = v
	}
	return d, nil
}

// ParseDeclarations reads a list of declarations written as JSON, as an
// app declares them (magpie.apps). Declare checks them.
func ParseDeclarations(b []byte) ([]Declaration, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(b, &raws); err != nil {
		return nil, fmt.Errorf("%w: the settings are a JSON list: %v", api.ErrInvalid, err)
	}
	out := make([]Declaration, 0, len(raws))
	for i, raw := range raws {
		d, err := decodeDecl(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: setting %d: %v", api.ErrInvalid, i, err)
		}
		out = append(out, d)
	}
	return out, nil
}

// Declared returns what an app declared through Declare, by key, without
// the built-in declarations: none when it declared nothing.
func (s *Settings) Declared(ctx context.Context, app string) ([]Declaration, error) {
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, "SELECT decl FROM magpie.setting_decls WHERE namespace = $1 ORDER BY key", app)
	if err != nil {
		return nil, err
	}
	raws, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return nil, err
	}
	out := make([]Declaration, 0, len(raws))
	for _, raw := range raws {
		d, err := decodeDecl(raw)
		if err != nil {
			return nil, fmt.Errorf("settings: a stored declaration of %s: %w", app, err)
		}
		out = append(out, d)
	}
	return out, nil
}

// Builtin reports whether a namespace's settings are built in, so no app
// declares them.
func (s *Settings) Builtin(namespace string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.builtin[namespace]) > 0
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// Declaration returns one declaration.
func (s *Settings) Declaration(ctx context.Context, namespace, key string) (Declaration, error) {
	if clientKey(namespace, key) {
		return ClientDeclaration(key)
	}
	ds, err := s.Declarations(ctx, namespace)
	if err != nil {
		return Declaration{}, err
	}
	for _, d := range ds {
		if d.Key == key {
			return d, nil
		}
	}
	return Declaration{}, fmt.Errorf("%w: %s declares no setting %s", api.ErrNotFound, namespace, key)
}

// sealContext binds a sealed value to its place. Spaces and people kept
// the form they had before members.
func sealContext(namespace, key string, at At) string {
	var space [16]byte
	who := at.Principal
	switch at.Scope {
	case ScopeSpace, ScopeMember:
		space = at.Space
	}
	return "settings/" + namespace + "/" + key + "/" + string(at.Scope) + "/" + hex.EncodeToString(space[:]) + "/" + who
}

func (a At) check() error {
	switch a.Scope {
	case ScopeDeployment, ScopeFixed:
		return fmt.Errorf("%w: %s values come from the server's config file", api.ErrInvalid, a.Scope)
	case ScopeDefault, ScopeGlobal:
	case ScopeSpace:
	case ScopeUser, ScopeMember:
		if a.Principal == "" {
			return fmt.Errorf("%w: a person's value needs a person", api.ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: %q is not a scope", api.ErrInvalid, a.Scope)
	}
	return nil
}

// Set sets a value at one layer. A lock is for default, global and space
// values: it stops the layers after it.
func (s *Settings) Set(ctx context.Context, namespace, key string, at At, v api.Value, locked bool, by string) error {
	d, err := s.Declaration(ctx, namespace, key)
	if err != nil {
		return err
	}
	if err := at.check(); err != nil {
		return err
	}
	if !d.Allows(at.Scope) {
		return fmt.Errorf("%w: %s cannot be set at scope %s", api.ErrInvalid, key, at.Scope)
	}
	if locked && !at.Scope.Lockable() {
		return fmt.Errorf("%w: a value at scope %s cannot be locked", api.ErrInvalid, at.Scope)
	}
	if err := d.Check(v); err != nil {
		return err
	}
	var plain, sealed []byte
	if d.Secret() {
		sealed = s.o.Key.Seal([]byte(v.(string)), sealContext(namespace, key, at))
	} else if plain, err = dyn.Marshal(v); err != nil {
		return err
	}
	_, err = dbtx.On(ctx, s.o.Pool).Exec(ctx, `INSERT INTO magpie.setting_values (namespace, key, scope, subject, value, sealed, locked, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (namespace, key, scope, subject)
		DO UPDATE SET value = EXCLUDED.value, sealed = EXCLUDED.sealed, locked = EXCLUDED.locked, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		namespace, key, string(at.Scope), at.Subject(), plain, sealed, locked, by)
	return err
}

// Reset takes the value at one layer away, so the next one shows through.
// It answers whether there was one.
func (s *Settings) Reset(ctx context.Context, namespace, key string, at At) (bool, error) {
	if _, err := s.Declaration(ctx, namespace, key); err != nil {
		return false, err
	}
	if err := at.check(); err != nil {
		return false, err
	}
	tag, err := dbtx.On(ctx, s.o.Pool).Exec(ctx, `DELETE FROM magpie.setting_values WHERE namespace = $1 AND key = $2 AND scope = $3 AND subject = $4`,
		namespace, key, string(at.Scope), at.Subject())
	return tag.RowsAffected() > 0, err
}

// Chain is the layers a target resolves through, from the weakest:
// default, the deployment's, global, each space from the
// outermost to the target's, the person, the person in the target's
// space. The server config's fixed values come first, locked, so they
// hold over the rest.
func (s *Settings) Chain(ctx context.Context, t Target) ([]At, error) {
	out := []At{{Scope: ScopeFixed}, {Scope: ScopeDefault}, {Scope: ScopeDeployment}, {Scope: ScopeGlobal}}
	if t.Space != nil {
		spaces, err := s.ancestors(ctx, *t.Space)
		if err != nil {
			return nil, err
		}
		for _, id := range spaces {
			out = append(out, At{Scope: ScopeSpace, Space: id})
		}
	}
	if t.Principal != "" {
		out = append(out, At{Scope: ScopeUser, Principal: t.Principal})
		if t.Space != nil {
			out = append(out, At{Scope: ScopeMember, Principal: t.Principal, Space: *t.Space})
		}
	}
	return out, nil
}

// ancestors are a space and the spaces it sits in, the outermost first.
// A space the table does not hold is a chain of its own.
func (s *Settings) ancestors(ctx context.Context, id [16]byte) ([][16]byte, error) {
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, `WITH RECURSIVE up(id, parent, depth) AS (
			SELECT id, parent, 0 FROM magpie.spaces WHERE id = $1
			UNION ALL
			SELECT s.id, s.parent, up.depth + 1 FROM magpie.spaces s JOIN up ON s.id = up.parent WHERE up.depth < 32
		) SELECT id FROM up ORDER BY depth DESC`, id)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		out = [][16]byte{id}
	}
	return out, nil
}

type stored struct {
	value  []byte
	sealed []byte
	locked bool
}

// values reads the values set on a chain's layers, by key and layer.
func (s *Settings) values(ctx context.Context, namespace string, key *string, chain []At) (map[string]map[string]stored, error) {
	scopes, subjects := make([]string, len(chain)), make([]string, len(chain))
	for i, a := range chain {
		scopes[i], subjects[i] = string(a.Scope), a.Subject()
	}
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, `SELECT v.key, v.scope, v.subject, v.value, v.sealed, v.locked
		FROM magpie.setting_values v JOIN unnest($3::text[], $4::text[]) AS c(scope, subject) ON v.scope = c.scope AND v.subject = c.subject
		WHERE v.namespace = $1 AND ($2::text IS NULL OR v.key = $2)`, namespace, key, scopes, subjects)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]stored{}
	for rows.Next() {
		var k, sc, subj string
		var r stored
		if err := rows.Scan(&k, &sc, &subj, &r.value, &r.sealed, &r.locked); err != nil {
			return nil, err
		}
		if out[k] == nil {
			out[k] = map[string]stored{}
		}
		out[k][sc+"|"+subj] = r
	}
	return out, rows.Err()
}

// resolve walks the chain from the weakest layer: each value set covers
// the ones before it, and a locked one ends the walk.
func (s *Settings) resolve(d Declaration, chain []At, set map[string]stored) (Resolved, stored, error) {
	out := Resolved{Declaration: d}
	var winner stored
	if d.Default != nil {
		out.From = ScopeDefault
		if !d.Secret() {
			out.Value = d.Default
		}
	}
	stopped := false
	for _, at := range chain {
		if !d.Allows(at.Scope) {
			continue
		}
		r, ok := set[at.key()]
		if at.Scope.fromConfig() {
			// The config's layers show only where they hold a value.
			if r, ok = s.configValue(d, at.Scope); !ok {
				continue
			}
		}
		l := Layer{At: at, Set: ok, Locked: ok && r.locked}
		if ok && !d.Secret() {
			v, err := dyn.Unmarshal(r.value)
			if err != nil {
				return out, winner, fmt.Errorf("settings: the value of %s: %w", d.Key, err)
			}
			l.Value = v
		}
		out.Layers = append(out.Layers, l)
		if !ok || stopped {
			continue
		}
		out.From, out.FromAt, out.Value, winner = at.Scope, at, l.Value, r
		if r.locked {
			stopped, out.Locked = true, true
		}
	}
	if out.From == ScopeDefault && out.FromAt.Scope == "" {
		out.FromAt = At{Scope: ScopeDefault}
	}
	return out, winner, nil
}

// configValue is the server config's value of a setting at one of its
// layers, if it has one that fits the declaration. A fixed value is
// locked.
func (s *Settings) configValue(d Declaration, sc Scope) (stored, bool) {
	raw, ok := s.config[sc][d.Key]
	if !ok {
		return stored{}, false
	}
	v, err := dyn.Unmarshal(raw)
	if err == nil {
		err = d.Check(v)
	}
	if err != nil {
		if _, seen := s.warned.LoadOrStore(string(sc)+"|"+d.Key, true); !seen {
			s.log.Warn("a value in the server's config does not fit its setting, and is left out", "scope", sc, "key", d.Key, "err", err)
		}
		return stored{}, false
	}
	return stored{value: raw, locked: sc == ScopeFixed}, true
}

// Get resolves one setting for a target.
func (s *Settings) Get(ctx context.Context, namespace, key string, t Target) (Resolved, error) {
	d, err := s.Declaration(ctx, namespace, key)
	if err != nil {
		return Resolved{}, err
	}
	chain, err := s.Chain(ctx, t)
	if err != nil {
		return Resolved{}, err
	}
	vs, err := s.values(ctx, namespace, &key, chain)
	if err != nil {
		return Resolved{}, err
	}
	r, _, err := s.resolve(d, chain, vs[key])
	return r, err
}

// List resolves every setting of a namespace for a target, by key.
func (s *Settings) List(ctx context.Context, namespace string, t Target) ([]Resolved, error) {
	ds, err := s.Declarations(ctx, namespace)
	if err != nil {
		return nil, err
	}
	chain, err := s.Chain(ctx, t)
	if err != nil {
		return nil, err
	}
	vs, err := s.values(ctx, namespace, nil, chain)
	if err != nil {
		return nil, err
	}
	out := make([]Resolved, 0, len(ds))
	for _, d := range ds {
		r, _, err := s.resolve(d, chain, vs[d.Key])
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Namespace is a namespace that declares settings.
type Namespace struct {
	Namespace string
	Count     int
}

// Namespaces lists the namespaces that declare settings, Magpie's first.
func (s *Settings) Namespaces(ctx context.Context) ([]Namespace, error) {
	counts := map[string]int{}
	s.mu.Lock()
	for ns, b := range s.builtin {
		counts[ns] += len(b)
	}
	s.mu.Unlock()
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, "SELECT namespace, count(*) FROM magpie.setting_decls GROUP BY namespace")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ns string
		var n int
		if err := rows.Scan(&ns, &n); err != nil {
			return nil, err
		}
		counts[ns] += n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Namespace, 0, len(counts))
	for ns, n := range counts {
		out = append(out, Namespace{ns, n})
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Namespace == "magpie") != (out[j].Namespace == "magpie") {
			return out[i].Namespace == "magpie"
		}
		return out[i].Namespace < out[j].Namespace
	})
	return out, nil
}

// SecretValue opens a secret setting as it resolves for a target, for the
// platform's own use; ok is false when it has no value.
func (s *Settings) SecretValue(ctx context.Context, namespace, key string, t Target) (string, bool, error) {
	d, err := s.Declaration(ctx, namespace, key)
	if err != nil {
		return "", false, err
	}
	if !d.Secret() {
		return "", false, fmt.Errorf("%w: %s is not a secret setting", api.ErrInvalid, key)
	}
	chain, err := s.Chain(ctx, t)
	if err != nil {
		return "", false, err
	}
	vs, err := s.values(ctx, namespace, &key, chain)
	if err != nil {
		return "", false, err
	}
	r, w, err := s.resolve(d, chain, vs[key])
	if err != nil {
		return "", false, err
	}
	if r.From == "" {
		return "", false, nil
	}
	if r.FromAt.Scope.fromConfig() {
		v, err := dyn.Unmarshal(w.value)
		if str, isStr := v.(string); err == nil && isStr {
			return str, true, nil
		}
		return "", false, nil
	}
	if r.FromAt.Scope == ScopeDefault && w.sealed == nil {
		if str, isStr := d.Default.(string); isStr {
			return str, true, nil
		}
		return "", false, nil
	}
	b, err := s.o.Key.Open(w.sealed, sealContext(namespace, key, r.FromAt))
	if err != nil {
		return "", false, fmt.Errorf("settings: opening %s: %w", key, err)
	}
	return string(b), true, nil
}

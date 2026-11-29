// Package settings keeps the settings plugins and Rookery declare. A
// setting's value resolves for a caller from their own value, then the
// space's, then the installation's (global), then the namespace's changed
// default, then the declared default. Secret settings are sealed at rest
// and their values never leave through Get or List; SecretValue reads one
// for the platform's own use, such as handing it to the plugin that
// declares it.
//
// Who may set what is the facet's to decide (platform/facets). This
// package keeps the declarations and the values.
//
// The installation's own key/value settings of phase 1 (api.Settings, the
// table rookery.settings) are something else and stay as they are.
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
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/jsonv"
	"github.com/aiviarium/rookery/platform/seal"
)

// Scope is where a value is set.
type Scope string

// Scopes, from the weakest to the strongest.
const (
	ScopeDefault Scope = "default"
	ScopeGlobal  Scope = "global"
	ScopeSpace   Scope = "space"
	ScopeUser    Scope = "user"
)

// Valid reports whether s is a scope.
func (s Scope) Valid() bool {
	switch s {
	case ScopeDefault, ScopeGlobal, ScopeSpace, ScopeUser:
		return true
	}
	return false
}

// Types a setting may have, as manifests name them.
var Types = []string{"string", "number", "integer", "boolean", "enum", "text", "secret", "json"}

// Declaration is what a setting is.
type Declaration struct {
	Namespace   string    `json:"namespace"`
	Key         string    `json:"key"`
	Title       string    `json:"title"`
	Description string    `json:"description,omitempty"`
	Type        string    `json:"type"`
	Default     api.Value `json:"default,omitempty"`
	Enum        []string  `json:"enum,omitempty"`
	// Scopes are where it may be set besides default; empty is all three.
	Scopes   []Scope  `json:"scopes,omitempty"`
	Category string   `json:"category,omitempty"`
	Unit     string   `json:"unit,omitempty"`
	Minimum  *float64 `json:"minimum,omitempty"`
	Maximum  *float64 `json:"maximum,omitempty"`
}

// Secret reports whether the setting's values are secret.
func (d Declaration) Secret() bool { return d.Type == "secret" }

// Allows reports whether a value may be set at a scope. The default may
// always be changed.
func (d Declaration) Allows(s Scope) bool {
	return s == ScopeDefault || len(d.Scopes) == 0 || slices.Contains(d.Scopes, s)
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
		f, ok := jsonv.Number(v)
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
		if _, err := jsonv.Marshal(v); err != nil {
			return bad("is a JSON value")
		}
	default:
		return bad("has a type this server does not know, %q", d.Type)
	}
	return nil
}

// Target is whom a value resolves for: a person (or "") and a space.
type Target struct {
	Principal string    // user:<sub>, or "" for no one's own values
	Space     *[16]byte // nil: no space's values
}

// Resolved is a setting as it resolves for a target.
type Resolved struct {
	Declaration Declaration
	// Value is the value, nil when there is none or it is secret.
	Value api.Value
	// From is where it came from: a scope, or "" when there is no value.
	From Scope
}

// At names one value: its scope, and the space or person for those.
type At struct {
	Scope     Scope
	Space     [16]byte // for ScopeSpace
	Principal string   // for ScopeUser
}

// Options configure Settings.
type Options struct {
	Pool *pgxpool.Pool
	Key  *seal.Key
	// Builtin are Rookery's own declarations, of namespace rookery.
	Builtin []Declaration
	Log     *slog.Logger
}

// Settings are the declared settings and their values.
type Settings struct {
	o   Options
	log *slog.Logger

	mu      sync.Mutex
	builtin map[string]map[string]Declaration
}

// New makes Settings.
func New(o Options) (*Settings, error) {
	if o.Pool == nil || o.Key == nil {
		return nil, errors.New("settings: a pool and a sealing key are required")
	}
	s := &Settings{o: o, log: o.Log, builtin: map[string]map[string]Declaration{}}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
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
	if !slices.Contains(Types, d.Type) {
		return fmt.Errorf("%w: setting %s has an unknown type %q", api.ErrInvalid, d.Key, d.Type)
	}
	if d.Type == "enum" && len(d.Enum) == 0 {
		return fmt.Errorf("%w: enum setting %s lists no values", api.ErrInvalid, d.Key)
	}
	for _, sc := range d.Scopes {
		if sc != ScopeGlobal && sc != ScopeSpace && sc != ScopeUser {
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

// manifest is the part of plugin.json this package reads.
type manifest struct {
	Contributes struct {
		Settings []struct {
			Key         string          `json:"key"`
			Title       string          `json:"title"`
			Type        string          `json:"type"`
			Default     json.RawMessage `json:"default"`
			Description string          `json:"description"`
			Enum        []string        `json:"enum"`
			Scopes      []Scope         `json:"scopes"`
			Category    string          `json:"category"`
			Unit        string          `json:"unit"`
			Minimum     *float64        `json:"minimum"`
			Maximum     *float64        `json:"maximum"`
		} `json:"settings"`
	} `json:"contributes"`
}

// Parse reads the settings a plugin's manifest declares. Each key is
// <plugin>.<name>; a plugin declares only its own.
func Parse(plugin string, manifestJSON []byte) ([]Declaration, error) {
	var m manifest
	if err := json.Unmarshal(manifestJSON, &m); err != nil {
		return nil, fmt.Errorf("%w: the manifest of %s: %v", api.ErrInvalid, plugin, err)
	}
	out := make([]Declaration, 0, len(m.Contributes.Settings))
	seen := map[string]bool{}
	for _, s := range m.Contributes.Settings {
		if !strings.HasPrefix(s.Key, plugin+".") || len(s.Key) == len(plugin)+1 {
			return nil, fmt.Errorf("%w: setting %q of %s is not named %s.<name>", api.ErrInvalid, s.Key, plugin, plugin)
		}
		if seen[s.Key] {
			return nil, fmt.Errorf("%w: setting %s is declared twice", api.ErrInvalid, s.Key)
		}
		seen[s.Key] = true
		d := Declaration{Namespace: plugin, Key: s.Key, Title: s.Title, Description: s.Description, Type: s.Type,
			Enum: s.Enum, Scopes: s.Scopes, Category: s.Category, Unit: s.Unit, Minimum: s.Minimum, Maximum: s.Maximum}
		if len(s.Default) > 0 && string(s.Default) != "null" {
			v, err := jsonv.Unmarshal(s.Default)
			if err != nil {
				return nil, fmt.Errorf("%w: the default of %s: %v", api.ErrInvalid, s.Key, err)
			}
			d.Default = v
		}
		if err := validDecl(d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// Declare replaces what a plugin declares with what its manifest says.
// Values of settings it no longer declares are kept, so declaring them
// again brings them back.
func (s *Settings) Declare(ctx context.Context, plugin string, manifestJSON []byte) error {
	ds, err := Parse(plugin, manifestJSON)
	if err != nil {
		return err
	}
	return dbtx.Begin(ctx, s.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.setting_decls WHERE namespace = $1", plugin); err != nil {
			return err
		}
		for _, d := range ds {
			b, err := json.Marshal(d)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO rookery.setting_decls (namespace, key, decl) VALUES ($1, $2, $3)", plugin, d.Key, b); err != nil {
				return err
			}
		}
		return nil
	})
}

// Forget removes a plugin's declarations, as when it is uninstalled. With
// purge, its values go too.
func (s *Settings) Forget(ctx context.Context, plugin string, purge bool) error {
	if _, err := dbtx.On(ctx, s.o.Pool).Exec(ctx, "DELETE FROM rookery.setting_decls WHERE namespace = $1", plugin); err != nil {
		return err
	}
	if purge {
		_, err := dbtx.On(ctx, s.o.Pool).Exec(ctx, "DELETE FROM rookery.setting_values WHERE namespace = $1", plugin)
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
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, "SELECT decl FROM rookery.setting_decls WHERE namespace = $1", namespace)
	if err != nil {
		return nil, err
	}
	raws, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return nil, err
	}
	for _, raw := range raws {
		var d Declaration
		if err := json.Unmarshal(raw, &d); err != nil {
			return nil, fmt.Errorf("settings: a stored declaration of %s: %w", namespace, err)
		}
		if d.Default != nil {
			if v, err := jsonv.Unmarshal(mustJSON(d.Default)); err == nil {
				d.Default = v
			}
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %s declares no settings", api.ErrNotFound, namespace)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// Declaration returns one declaration.
func (s *Settings) Declaration(ctx context.Context, namespace, key string) (Declaration, error) {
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

func sealContext(namespace, key string, at At) string {
	return "settings/" + namespace + "/" + key + "/" + string(at.Scope) + "/" + hex.EncodeToString(at.Space[:]) + "/" + at.Principal
}

func (a At) args() (space *[16]byte, principal *string) {
	switch a.Scope {
	case ScopeSpace:
		id := a.Space
		return &id, nil
	case ScopeUser:
		p := a.Principal
		return nil, &p
	}
	return nil, nil
}

// Set sets a value at one scope.
func (s *Settings) Set(ctx context.Context, namespace, key string, at At, v api.Value, by string) error {
	d, err := s.Declaration(ctx, namespace, key)
	if err != nil {
		return err
	}
	if !at.Scope.Valid() {
		return fmt.Errorf("%w: %q is not a scope", api.ErrInvalid, at.Scope)
	}
	if !d.Allows(at.Scope) {
		return fmt.Errorf("%w: %s cannot be set at scope %s", api.ErrInvalid, key, at.Scope)
	}
	if at.Scope == ScopeUser && at.Principal == "" {
		return fmt.Errorf("%w: a person's value needs a person", api.ErrInvalid)
	}
	if err := d.Check(v); err != nil {
		return err
	}
	var plain, sealed []byte
	if d.Secret() {
		sealed = s.o.Key.Seal([]byte(v.(string)), sealContext(namespace, key, at))
	} else if plain, err = jsonv.Marshal(v); err != nil {
		return err
	}
	space, principal := at.args()
	_, err = dbtx.On(ctx, s.o.Pool).Exec(ctx, `INSERT INTO rookery.setting_values (namespace, key, scope, space_id, principal, value, sealed, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (namespace, key, scope, coalesce(space_id, '00000000-0000-0000-0000-000000000000'), coalesce(principal, ''))
		DO UPDATE SET value = EXCLUDED.value, sealed = EXCLUDED.sealed, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		namespace, key, string(at.Scope), space, principal, plain, sealed, by)
	return err
}

// Reset takes the value at one scope away, so the next one shows through.
// It answers whether there was one.
func (s *Settings) Reset(ctx context.Context, namespace, key string, at At) (bool, error) {
	if _, err := s.Declaration(ctx, namespace, key); err != nil {
		return false, err
	}
	space, principal := at.args()
	tag, err := dbtx.On(ctx, s.o.Pool).Exec(ctx, `DELETE FROM rookery.setting_values WHERE namespace = $1 AND key = $2 AND scope = $3
		AND space_id IS NOT DISTINCT FROM $4 AND principal IS NOT DISTINCT FROM $5`, namespace, key, string(at.Scope), space, principal)
	return tag.RowsAffected() > 0, err
}

type stored struct {
	key    string
	scope  Scope
	space  *[16]byte
	who    *string
	value  []byte
	sealed []byte
	at     time.Time
}

// values reads every value that may resolve for t, strongest first per key.
func (s *Settings) values(ctx context.Context, namespace string, key *string, t Target) (map[string]stored, error) {
	var principal *string
	if t.Principal != "" {
		principal = &t.Principal
	}
	rows, err := dbtx.On(ctx, s.o.Pool).Query(ctx, `SELECT DISTINCT ON (key) key, scope, space_id, principal, value, sealed, updated_at
		FROM rookery.setting_values
		WHERE namespace = $1 AND ($2::text IS NULL OR key = $2)
		  AND (scope IN ('default', 'global') OR (scope = 'user' AND principal = $3) OR (scope = 'space' AND space_id = $4))
		ORDER BY key, CASE scope WHEN 'user' THEN 0 WHEN 'space' THEN 1 WHEN 'global' THEN 2 ELSE 3 END`,
		namespace, key, principal, t.Space)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]stored{}
	for rows.Next() {
		var r stored
		var sc string
		if err := rows.Scan(&r.key, &sc, &r.space, &r.who, &r.value, &r.sealed, &r.at); err != nil {
			return nil, err
		}
		r.scope = Scope(sc)
		out[r.key] = r
	}
	return out, rows.Err()
}

func (s *Settings) resolve(d Declaration, r stored, found bool) (Resolved, error) {
	out := Resolved{Declaration: d}
	if !found {
		if d.Default != nil {
			out.From = ScopeDefault
			if !d.Secret() {
				out.Value = d.Default
			}
		}
		return out, nil
	}
	out.From = r.scope
	if d.Secret() {
		return out, nil
	}
	v, err := jsonv.Unmarshal(r.value)
	if err != nil {
		return out, fmt.Errorf("settings: the value of %s: %w", d.Key, err)
	}
	out.Value = v
	return out, nil
}

// Get resolves one setting for a target.
func (s *Settings) Get(ctx context.Context, namespace, key string, t Target) (Resolved, error) {
	d, err := s.Declaration(ctx, namespace, key)
	if err != nil {
		return Resolved{}, err
	}
	vs, err := s.values(ctx, namespace, &key, t)
	if err != nil {
		return Resolved{}, err
	}
	r, ok := vs[key]
	return s.resolve(d, r, ok)
}

// List resolves every setting of a namespace for a target, by key.
func (s *Settings) List(ctx context.Context, namespace string, t Target) ([]Resolved, error) {
	ds, err := s.Declarations(ctx, namespace)
	if err != nil {
		return nil, err
	}
	vs, err := s.values(ctx, namespace, nil, t)
	if err != nil {
		return nil, err
	}
	out := make([]Resolved, 0, len(ds))
	for _, d := range ds {
		r, ok := vs[d.Key]
		res, err := s.resolve(d, r, ok)
		if err != nil {
			return nil, err
		}
		out = append(out, res)
	}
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
	vs, err := s.values(ctx, namespace, &key, t)
	if err != nil {
		return "", false, err
	}
	r, ok := vs[key]
	if !ok {
		if str, isStr := d.Default.(string); isStr {
			return str, true, nil
		}
		return "", false, nil
	}
	at := At{Scope: r.scope}
	if r.space != nil {
		at.Space = *r.space
	}
	if r.who != nil {
		at.Principal = *r.who
	}
	b, err := s.o.Key.Open(r.sealed, sealContext(namespace, key, at))
	if err != nil {
		return "", false, fmt.Errorf("settings: opening %s: %w", key, err)
	}
	return string(b), true, nil
}

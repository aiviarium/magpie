// Package connections keeps accounts at outside services. A connection
// has a type, a plain config the type's schema checks, and named secrets,
// sealed together at rest. Rookery declares the types registry and http;
// plugins declare more in their manifests, as <plugin>.<type>.
//
// Secrets go in by name and come back out only through Secrets, which the
// facet calls for the plugin that declares the connection's type
// (Credentials.resolve). Who may see or change which connection is the
// facet's to decide.
package connections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
	"github.com/aiviarium/rookery/platform/internal/ids"
	"github.com/aiviarium/rookery/platform/internal/jsonv"
	"github.com/aiviarium/rookery/platform/seal"
)

// Scope is whose a connection is.
type Scope string

// Scopes.
const (
	ScopeGlobal Scope = "global"
	ScopeSpace  Scope = "space"
	ScopeUser   Scope = "user"
)

// Valid reports whether s is a scope.
func (s Scope) Valid() bool { return s == ScopeGlobal || s == ScopeSpace || s == ScopeUser }

// SecretField is a secret a type holds.
type SecretField struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Label    string `json:"label,omitempty"`
}

// Type is a type of connection.
type Type struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Plugin string `json:"plugin,omitempty"` // "" for Rookery's own
	// Config is the JSON Schema of the plain config, decoded.
	Config   map[string]any `json:"config"`
	Secrets  []SecretField  `json:"secrets"`
	Scopes   []Scope        `json:"scopes,omitempty"` // empty: all
	Testable bool           `json:"testable"`
	// probe is what a built-in type's test asks for after the url.
	probe string
}

// Allows reports whether a connection of the type may be made in a scope.
func (t Type) Allows(s Scope) bool { return len(t.Scopes) == 0 || slices.Contains(t.Scopes, s) }

func (t Type) secret(name string) (SecretField, bool) {
	for _, s := range t.Secrets {
		if s.Name == name {
			return s, true
		}
	}
	return SecretField{}, false
}

// Builtin are Rookery's own types.
var Builtin = []Type{
	{ID: "registry", Label: "Container registry", probe: "/v2/", Testable: true,
		Config: map[string]any{"type": "object", "required": []any{"url"}, "additionalProperties": false,
			"properties": map[string]any{"url": map[string]any{"type": "string", "format": "uri"}, "username": map[string]any{"type": "string"}}},
		Secrets: []SecretField{{Name: "password", Label: "Password"}}},
	{ID: "http", Label: "HTTP service", Testable: true,
		Config: map[string]any{"type": "object", "required": []any{"url"}, "additionalProperties": false,
			"properties": map[string]any{"url": map[string]any{"type": "string", "format": "uri"}}},
		Secrets: []SecretField{{Name: "token", Label: "Token"}}},
}

// Connection is a connection without its secrets.
type Connection struct {
	ID        [16]byte
	Type      string
	Name      string
	Scope     Scope
	Space     *[16]byte // for ScopeSpace
	Owner     string    // the person's principal, for ScopeUser
	Config    api.Values
	Secrets   []string // the names of the secrets it has set
	CreatedBy string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// New is a connection to make.
type New struct {
	Type    string
	Name    string
	Scope   Scope
	Space   [16]byte // for ScopeSpace
	Owner   string   // for ScopeUser
	Config  api.Values
	Secrets map[string][]byte
	By      string
}

// Change changes a connection. Its type and scope stay.
type Change struct {
	Name   *string
	Config api.Values // nil keeps the config
	Set    map[string][]byte
	Clear  []string
}

// Query selects connections: the global ones, a person's own and some
// spaces'.
type Query struct {
	Type   string     // "" for all
	Types  []string   // when not nil, only these types
	Owner  string     // the person whose own to include, or ""
	Spaces [][16]byte // the spaces whose to include
}

// Tested is what a service answered a test.
type Tested struct {
	OK      bool
	Message string
	Status  uint64 // the HTTP status, 0 when there was none
}

// Tester tests a connection of a plugin-declared type by asking the
// declaring plugin's host half, which EXT wires in. secrets are the
// connection's own.
type Tester func(ctx context.Context, plugin string, c Connection, secrets map[string][]byte) (Tested, error)

// Options configure Connections.
type Options struct {
	Pool *pgxpool.Pool
	Key  *seal.Key
	// Tester tests connections of plugins' types; nil: they cannot be
	// tested yet.
	Tester Tester
	// AllowPrivate lets a test reach loopback and private addresses,
	// which it otherwise refuses so that whoever makes a connection
	// cannot make the server probe its own network. For tests and labs.
	AllowPrivate bool
	// TestTimeout bounds a built-in test (default 10 s).
	TestTimeout time.Duration
	Log         *slog.Logger
}

// Connections are the connections and their types.
type Connections struct {
	o   Options
	log *slog.Logger
}

// Open makes Connections.
func Open(o Options) (*Connections, error) {
	if o.Pool == nil || o.Key == nil {
		return nil, errors.New("connections: a pool and a sealing key are required")
	}
	if o.TestTimeout <= 0 {
		o.TestTimeout = 10 * time.Second
	}
	c := &Connections{o: o, log: o.Log}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	return c, nil
}

// SetTester sets what tests plugins' types.
func (c *Connections) SetTester(t Tester) { c.o.Tester = t }

// ---- types

type declared struct {
	ID          string          `json:"id"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Fields      json.RawMessage `json:"fields"`
	Secret      []string        `json:"secret"`
	Scopes      []Scope         `json:"scopes"`
	Test        bool            `json:"test"`
	TestHandler *struct {
		Service string `json:"service"`
		Method  string `json:"method"`
	} `json:"testHandler"`
}

// ParseTypes reads the connection types a plugin's manifest declares
// (contributes.connectionTypes). Each is named <plugin>.<type>; the fields
// a type names as secret leave its config schema and become its secrets.
func ParseTypes(plugin string, manifestJSON []byte) ([]Type, error) {
	var m struct {
		Contributes struct {
			ConnectionTypes []declared `json:"connectionTypes"`
		} `json:"contributes"`
	}
	if err := json.Unmarshal(manifestJSON, &m); err != nil {
		return nil, fmt.Errorf("%w: the manifest of %s: %v", api.ErrInvalid, plugin, err)
	}
	var out []Type
	seen := map[string]bool{}
	for _, d := range m.Contributes.ConnectionTypes {
		bad := func(f string, a ...any) error {
			return fmt.Errorf("%w: connection type %q of %s %s", api.ErrInvalid, d.ID, plugin, fmt.Sprintf(f, a...))
		}
		// A declaration cannot claim another plugin's credentials.
		if !strings.HasPrefix(d.ID, plugin+".") || len(d.ID) == len(plugin)+1 {
			return nil, bad("is not named %s.<type>", plugin)
		}
		if seen[d.ID] {
			return nil, bad("is declared twice")
		}
		seen[d.ID] = true
		if d.Title == "" {
			return nil, bad("has no title")
		}
		v, err := jsonv.Unmarshal(d.Fields)
		if err != nil {
			return nil, bad("has fields that are not JSON")
		}
		schema, ok := v.(map[string]any)
		if !ok || schema["type"] != "object" {
			return nil, bad("has fields that are not the JSON Schema of an object")
		}
		props, _ := schema["properties"].(map[string]any)
		required, _ := schema["required"].([]any)
		t := Type{ID: d.ID, Label: d.Title, Plugin: plugin, Scopes: d.Scopes, Testable: d.Test || d.TestHandler != nil}
		for _, s := range t.Scopes {
			if !s.Valid() {
				return nil, bad("has an unknown scope %q", s)
			}
		}
		for _, name := range d.Secret {
			if _, ok := props[name]; !ok {
				return nil, bad("names a secret %s that is not one of its fields", name)
			}
			label := name
			if p, ok := props[name].(map[string]any); ok {
				if title, ok := p["title"].(string); ok && title != "" {
					label = title
				}
			}
			delete(props, name)
			req := false
			required = slices.DeleteFunc(required, func(r any) bool {
				if r == name {
					req = true
					return true
				}
				return false
			})
			t.Secrets = append(t.Secrets, SecretField{Name: name, Required: req, Label: label})
		}
		if props != nil {
			schema["properties"] = props
		}
		if required != nil {
			schema["required"] = required
		}
		schema["additionalProperties"] = false
		t.Config = schema
		out = append(out, t)
	}
	return out, nil
}

// Declare replaces the types a plugin declares with those of its manifest.
// Connections of types it no longer declares stay, unusable until a type
// of that id is declared again.
func (c *Connections) Declare(ctx context.Context, plugin string, manifestJSON []byte) error {
	ts, err := ParseTypes(plugin, manifestJSON)
	if err != nil {
		return err
	}
	return dbtx.Begin(ctx, c.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM rookery.connection_types WHERE plugin = $1", plugin); err != nil {
			return err
		}
		for _, t := range ts {
			b, err := json.Marshal(t)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO rookery.connection_types (id, plugin, decl) VALUES ($1, $2, $3)", t.ID, plugin, b); err != nil {
				var pe *pgconn.PgError
				if errors.As(err, &pe) && pe.Code == "23505" {
					return fmt.Errorf("%w: connection type %s is declared by another plugin", api.ErrExists, t.ID)
				}
				return err
			}
		}
		return nil
	})
}

// Forget removes a plugin's types, as when it is uninstalled. With purge,
// the connections of its types go too.
func (c *Connections) Forget(ctx context.Context, plugin string, purge bool) error {
	return dbtx.Begin(ctx, c.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		if purge {
			if _, err := tx.Exec(ctx, `DELETE FROM rookery.connections WHERE type IN
				(SELECT id FROM rookery.connection_types WHERE plugin = $1)`, plugin); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, "DELETE FROM rookery.connection_types WHERE plugin = $1", plugin)
		return err
	})
}

// Types returns every type: Rookery's, then the plugins' by id.
func (c *Connections) Types(ctx context.Context) ([]Type, error) {
	out := slices.Clone(Builtin)
	rows, err := dbtx.On(ctx, c.o.Pool).Query(ctx, "SELECT decl FROM rookery.connection_types ORDER BY id")
	if err != nil {
		return nil, err
	}
	raws, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return nil, err
	}
	for _, raw := range raws {
		t, err := decodeType(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func decodeType(raw []byte) (Type, error) {
	var t Type
	if err := json.Unmarshal(raw, &t); err != nil {
		return t, fmt.Errorf("connections: a stored type: %w", err)
	}
	// Numbers in the schema as the checker reads them.
	if v, err := jsonv.Unmarshal(mustJSON(t.Config)); err == nil {
		t.Config, _ = v.(map[string]any)
	}
	return t, nil
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// Type returns one type.
func (c *Connections) Type(ctx context.Context, id string) (Type, error) {
	for _, t := range Builtin {
		if t.ID == id {
			return t, nil
		}
	}
	var raw []byte
	err := dbtx.On(ctx, c.o.Pool).QueryRow(ctx, "SELECT decl FROM rookery.connection_types WHERE id = $1", id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return Type{}, fmt.Errorf("%w: there is no type of connection %s", api.ErrNotFound, id)
	}
	if err != nil {
		return Type{}, err
	}
	return decodeType(raw)
}

// ---- checks

// Problem is an input that breaks a rule, with where.
type Problem struct {
	Path    []string
	Message string
}

func (p *Problem) Error() string { return p.Message }
func (p *Problem) Unwrap() error { return api.ErrInvalid }

func problem(path []string, f string, a ...any) error {
	return &Problem{Path: path, Message: fmt.Sprintf(f, a...)}
}

func checkConfig(t Type, config api.Values) error {
	for _, s := range t.Secrets {
		if _, ok := config[s.Name]; ok {
			return problem([]string{"config", s.Name}, "%s is a secret of %s: send it in secrets, not in the config", s.Name, t.ID)
		}
	}
	if p := jsonv.Check(t.Config, map[string]any(config)); p != nil {
		return problem(append([]string{"config"}, p.Path...), "the config does not fit %s: %s", t.ID, p.Error())
	}
	if t.Plugin == "" {
		u, _ := config["url"].(string)
		if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
			return problem([]string{"config", "url"}, "a %s connection's url is http:// or https://", t.ID)
		}
	}
	return nil
}

func checkSecrets(t Type, secrets map[string][]byte) error {
	for name := range secrets {
		if _, ok := t.secret(name); !ok {
			return problem([]string{"secrets", name}, "%s is not a secret of %s", name, t.ID)
		}
	}
	for _, s := range t.Secrets {
		if s.Required && len(secrets[s.Name]) == 0 {
			return problem([]string{"secrets", s.Name}, "a %s connection needs %s", t.ID, s.Name)
		}
	}
	return nil
}

func checkName(name string) error {
	if strings.TrimSpace(name) == "" || len(name) > 200 {
		return problem([]string{"name"}, "a connection's name is 1 to 200 characters")
	}
	return nil
}

// ---- rows

const cols = "id, type, name, scope, space_id, owner, config, secret_names, created_by, created_at, updated_at"

func scan(r pgx.Row) (Connection, error) {
	var c Connection
	var scope string
	var owner *string
	var config []byte
	err := r.Scan(&c.ID, &c.Type, &c.Name, &scope, &c.Space, &owner, &config, &c.Secrets, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return c, err
	}
	c.Scope = Scope(scope)
	if owner != nil {
		c.Owner = *owner
	}
	v, err := jsonv.Unmarshal(config)
	if err != nil {
		return c, err
	}
	c.Config, _ = v.(map[string]any)
	if c.Config == nil {
		c.Config = api.Values{}
	}
	return c, nil
}

func sealContext(id [16]byte) string { return "connections/" + ids.Hex(id) }

func (c *Connections) seal(id [16]byte, secrets map[string][]byte) ([]byte, []string, error) {
	if len(secrets) == 0 {
		return nil, []string{}, nil
	}
	b, err := json.Marshal(secrets) // []byte values as base64
	if err != nil {
		return nil, nil, err
	}
	names := slices.Sorted(maps.Keys(secrets))
	return c.o.Key.Seal(b, sealContext(id)), names, nil
}

func unique(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return fmt.Errorf("%w: there is a connection of that type with that name there", api.ErrExists)
	}
	return err
}

// Create makes a connection, after checking its config and secrets
// against its type.
func (c *Connections) Create(ctx context.Context, n New) (Connection, error) {
	if err := checkName(n.Name); err != nil {
		return Connection{}, err
	}
	if !n.Scope.Valid() {
		return Connection{}, problem([]string{"scope"}, "%q is not a scope", n.Scope)
	}
	t, err := c.Type(ctx, n.Type)
	if err != nil {
		return Connection{}, err
	}
	if !t.Allows(n.Scope) {
		return Connection{}, problem([]string{"scope"}, "a %s connection cannot be made with scope %s", t.ID, n.Scope)
	}
	if n.Config == nil {
		n.Config = api.Values{}
	}
	if err := checkConfig(t, n.Config); err != nil {
		return Connection{}, err
	}
	secrets := nonEmpty(n.Secrets)
	if err := checkSecrets(t, secrets); err != nil {
		return Connection{}, err
	}
	id := ids.New()
	sealed, names, err := c.seal(id, secrets)
	if err != nil {
		return Connection{}, err
	}
	config, err := jsonv.Marshal(n.Config)
	if err != nil {
		return Connection{}, err
	}
	var space *[16]byte
	var owner *string
	switch n.Scope {
	case ScopeSpace:
		space = &n.Space
	case ScopeUser:
		if n.Owner == "" {
			return Connection{}, problem([]string{"scope"}, "a person's connection needs a person")
		}
		owner = &n.Owner
	}
	got, err := scan(dbtx.On(ctx, c.o.Pool).QueryRow(ctx, `INSERT INTO rookery.connections (id, type, name, scope, space_id, owner, config, secret_names, sealed, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING `+cols,
		id, n.Type, strings.TrimSpace(n.Name), string(n.Scope), space, owner, config, names, sealed, n.By))
	return got, unique(err)
}

func nonEmpty(m map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		if len(v) > 0 {
			out[k] = v
		}
	}
	return out
}

// Get returns a connection.
func (c *Connections) Get(ctx context.Context, id [16]byte) (Connection, error) {
	got, err := scan(dbtx.On(ctx, c.o.Pool).QueryRow(ctx, "SELECT "+cols+" FROM rookery.connections WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return got, fmt.Errorf("%w: no such connection", api.ErrNotFound)
	}
	return got, err
}

// List returns the connections a query selects, by type, name and scope.
func (c *Connections) List(ctx context.Context, q Query) ([]Connection, error) {
	var typ, owner *string
	if q.Type != "" {
		typ = &q.Type
	}
	if q.Owner != "" {
		owner = &q.Owner
	}
	spaces := q.Spaces
	if spaces == nil {
		spaces = [][16]byte{}
	}
	rows, err := dbtx.On(ctx, c.o.Pool).Query(ctx, `SELECT `+cols+` FROM rookery.connections
		WHERE ($1::text IS NULL OR type = $1) AND ($4::text[] IS NULL OR type = ANY ($4))
		  AND (scope = 'global' OR owner = $2 OR space_id = ANY ($3))
		ORDER BY type, lower(name), scope`, typ, owner, spaces, q.Types)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Connection, error) { return scan(r) })
}

// Find returns the connection of a type and name a person reaches in a
// space: their own first, then the space's, then the global one.
func (c *Connections) Find(ctx context.Context, typ, name, owner string, space *[16]byte) (Connection, error) {
	var o *string
	if owner != "" {
		o = &owner
	}
	got, err := scan(dbtx.On(ctx, c.o.Pool).QueryRow(ctx, `SELECT `+cols+` FROM rookery.connections
		WHERE type = $1 AND lower(name) = lower($2) AND (scope = 'global' OR owner = $3 OR space_id = $4)
		ORDER BY CASE scope WHEN 'user' THEN 0 WHEN 'space' THEN 1 ELSE 2 END LIMIT 1`, typ, name, o, space))
	if errors.Is(err, pgx.ErrNoRows) {
		return got, fmt.Errorf("%w: no %s connection named %s", api.ErrNotFound, typ, name)
	}
	return got, err
}

// Secrets opens a connection's secrets.
func (c *Connections) Secrets(ctx context.Context, id [16]byte) (map[string][]byte, error) {
	var sealed []byte
	err := dbtx.On(ctx, c.o.Pool).QueryRow(ctx, "SELECT sealed FROM rookery.connections WHERE id = $1", id).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: no such connection", api.ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	return c.open(id, sealed)
}

func (c *Connections) open(id [16]byte, sealed []byte) (map[string][]byte, error) {
	out := map[string][]byte{}
	if len(sealed) == 0 {
		return out, nil
	}
	b, err := c.o.Key.Open(sealed, sealContext(id))
	if err != nil {
		return nil, fmt.Errorf("connections: opening the secrets of %s: %w", ids.Hex(id), err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("connections: the secrets of %s: %w", ids.Hex(id), err)
	}
	return out, nil
}

// Update changes a connection, checking the result against its type.
func (c *Connections) Update(ctx context.Context, id [16]byte, ch Change) (Connection, error) {
	var out Connection
	err := dbtx.Begin(ctx, c.o.Pool, func(ctx context.Context, tx pgx.Tx) error {
		cur, err := scan(tx.QueryRow(ctx, "SELECT "+cols+" FROM rookery.connections WHERE id = $1 FOR UPDATE", id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no such connection", api.ErrNotFound)
		}
		if err != nil {
			return err
		}
		t, err := c.Type(ctx, cur.Type)
		if err != nil {
			return err
		}
		name := cur.Name
		if ch.Name != nil {
			if err := checkName(*ch.Name); err != nil {
				return err
			}
			name = strings.TrimSpace(*ch.Name)
		}
		config := cur.Config
		if ch.Config != nil {
			config = ch.Config
			if err := checkConfig(t, config); err != nil {
				return err
			}
		}
		var sealed []byte
		names := cur.Secrets
		if len(ch.Set) > 0 || len(ch.Clear) > 0 {
			var raw []byte
			if err := tx.QueryRow(ctx, "SELECT sealed FROM rookery.connections WHERE id = $1", id).Scan(&raw); err != nil {
				return err
			}
			secrets, err := c.open(id, raw)
			if err != nil {
				return err
			}
			for _, n := range ch.Clear {
				if s, ok := t.secret(n); ok && s.Required {
					return problem([]string{"clearSecrets"}, "%s is required by %s and cannot be cleared", n, t.ID)
				}
				delete(secrets, n)
			}
			maps.Copy(secrets, nonEmpty(ch.Set))
			for n := range ch.Set {
				if _, ok := t.secret(n); !ok {
					return problem([]string{"setSecrets", n}, "%s is not a secret of %s", n, t.ID)
				}
			}
			if err := checkSecrets(t, secrets); err != nil {
				return err
			}
			if sealed, names, err = c.seal(id, secrets); err != nil {
				return err
			}
			if len(secrets) == 0 {
				sealed = nil
			}
		} else {
			if err := tx.QueryRow(ctx, "SELECT sealed FROM rookery.connections WHERE id = $1", id).Scan(&sealed); err != nil {
				return err
			}
		}
		cj, err := jsonv.Marshal(config)
		if err != nil {
			return err
		}
		out, err = scan(tx.QueryRow(ctx, `UPDATE rookery.connections SET name = $2, config = $3, secret_names = $4, sealed = $5, updated_at = now()
			WHERE id = $1 RETURNING `+cols, id, name, cj, names, sealed))
		return unique(err)
	})
	return out, err
}

// Remove removes a connection and its secrets; it answers whether there
// was one.
func (c *Connections) Remove(ctx context.Context, id [16]byte) (bool, error) {
	tag, err := dbtx.On(ctx, c.o.Pool).Exec(ctx, "DELETE FROM rookery.connections WHERE id = $1", id)
	return tag.RowsAffected() > 0, err
}

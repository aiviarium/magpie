package plugins

import (
	"context"
	"errors"
	"fmt"
	"github.com/aiviarium/rookery/platform/api/plugindef"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/internal/dbtx"
)

// Record is an installed plugin: the one record Rookery keeps of it.
type Record struct {
	ID string
	// Source and Commit are where it was installed from.
	Source  string
	Commit  string
	Version string
	// Manifest is plugin.json and Definition the encoded definition, as
	// they were reviewed and accepted.
	Manifest   []byte
	Definition []byte
	// Dir is the folder its server and client halves run from, or "".
	Dir         string
	Enabled     bool
	Problem     string // why it does not run, or ""
	InstalledAt time.Time
	UpdatedAt   time.Time
}

// Decode reads a record's manifest and definition.
func (r Record) Decode() (*plugindef.Manifest, *plugindef.Definition, error) {
	m, err := plugindef.ParseManifest(r.Manifest)
	if err != nil {
		return nil, nil, err
	}
	d, err := plugindef.DecodeDefinition(r.Definition)
	if err != nil {
		return nil, nil, fmt.Errorf("plugin %s: %w", r.ID, err)
	}
	return m, d, nil
}

// Store keeps the installed plugins and the Web Profile's sealed keys.
type Store interface {
	List(ctx context.Context) ([]Record, error)
	Get(ctx context.Context, id string) (Record, error) // api.ErrNotFound
	Put(ctx context.Context, r Record) error
	Delete(ctx context.Context, id string) error
	// SetProblem records why a plugin does not run ("" clears it).
	SetProblem(ctx context.Context, id, problem string) error
	// Key returns a sealed key by name; ok false when there is none.
	Key(ctx context.Context, name string) (sealed []byte, ok bool, err error)
	// AddKey stores a sealed key unless one of the name is there, and
	// returns the one stored, so two servers starting at once agree.
	AddKey(ctx context.Context, name string, sealed []byte) ([]byte, error)
}

// MemoryStore is a Store in memory, for tests.
type MemoryStore struct {
	mu      sync.Mutex
	plugins map[string]Record
	keys    map[string][]byte
}

// NewMemoryStore makes an empty one.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{plugins: map[string]Record{}, keys: map[string][]byte{}}
}

func (m *MemoryStore) List(context.Context) ([]Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Record, 0, len(m.plugins))
	for _, r := range m.plugins {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *MemoryStore) Get(_ context.Context, id string) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.plugins[id]
	if !ok {
		return Record{}, fmt.Errorf("plugin %s: %w", id, api.ErrNotFound)
	}
	return r, nil
}

func (m *MemoryStore) Put(_ context.Context, r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	if old, ok := m.plugins[r.ID]; ok {
		r.InstalledAt = old.InstalledAt
	} else {
		r.InstalledAt = now
	}
	r.UpdatedAt = now
	m.plugins[r.ID] = r
	return nil
}

func (m *MemoryStore) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.plugins, id)
	return nil
}

func (m *MemoryStore) SetProblem(_ context.Context, id, problem string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.plugins[id]; ok {
		r.Problem = problem
		m.plugins[id] = r
	}
	return nil
}

func (m *MemoryStore) Key(_ context.Context, name string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, ok := m.keys[name]
	return k, ok, nil
}

func (m *MemoryStore) AddKey(_ context.Context, name string, sealed []byte) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if k, ok := m.keys[name]; ok {
		return k, nil
	}
	m.keys[name] = sealed
	return sealed, nil
}

// PGStore is a Store in Postgres: rookery.plugins and rookery.web_keys
// (migration 0170).
type PGStore struct{ Pool *pgxpool.Pool }

const recordCols = "id, dir, source, source_commit, version, manifest, definition, enabled, problem, installed_at, updated_at"

func scanRecord(row pgx.Row) (Record, error) {
	var r Record
	err := row.Scan(&r.ID, &r.Dir, &r.Source, &r.Commit, &r.Version, &r.Manifest, &r.Definition, &r.Enabled, &r.Problem, &r.InstalledAt, &r.UpdatedAt)
	return r, err
}

func (s *PGStore) List(ctx context.Context) ([]Record, error) {
	rows, err := dbtx.On(ctx, s.Pool).Query(ctx, "SELECT "+recordCols+" FROM rookery.plugins ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *PGStore) Get(ctx context.Context, id string) (Record, error) {
	r, err := scanRecord(dbtx.On(ctx, s.Pool).QueryRow(ctx, "SELECT "+recordCols+" FROM rookery.plugins WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, fmt.Errorf("plugin %s: %w", id, api.ErrNotFound)
	}
	return r, err
}

func (s *PGStore) Put(ctx context.Context, r Record) error {
	_, err := dbtx.On(ctx, s.Pool).Exec(ctx, `INSERT INTO rookery.plugins (id, dir, source, source_commit, version, manifest, definition, enabled, problem)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (id) DO UPDATE SET dir = $2, source = $3, source_commit = $4, version = $5, manifest = $6,
			definition = $7, enabled = $8, problem = $9, updated_at = now()`,
		r.ID, r.Dir, r.Source, r.Commit, r.Version, r.Manifest, r.Definition, r.Enabled, r.Problem)
	return err
}

func (s *PGStore) Delete(ctx context.Context, id string) error {
	_, err := dbtx.On(ctx, s.Pool).Exec(ctx, "DELETE FROM rookery.plugins WHERE id = $1", id)
	return err
}

func (s *PGStore) SetProblem(ctx context.Context, id, problem string) error {
	_, err := dbtx.On(ctx, s.Pool).Exec(ctx, "UPDATE rookery.plugins SET problem = $2, updated_at = now() WHERE id = $1", id, problem)
	return err
}

func (s *PGStore) Key(ctx context.Context, name string) ([]byte, bool, error) {
	var b []byte
	err := dbtx.On(ctx, s.Pool).QueryRow(ctx, "SELECT sealed FROM rookery.web_keys WHERE name = $1", name).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	return b, err == nil, err
}

func (s *PGStore) AddKey(ctx context.Context, name string, sealed []byte) ([]byte, error) {
	if _, err := dbtx.On(ctx, s.Pool).Exec(ctx, "INSERT INTO rookery.web_keys (name, sealed) VALUES ($1, $2) ON CONFLICT (name) DO NOTHING",
		name, sealed); err != nil {
		return nil, err
	}
	b, _, err := s.Key(ctx, name)
	return b, err
}

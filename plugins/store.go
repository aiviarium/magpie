package plugins

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/aiviarium/rookery/platform/api"
	"github.com/aiviarium/rookery/platform/api/plugindef"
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
	m.putLocked(r)
	return nil
}

func (m *MemoryStore) putLocked(r Record) {
	now := time.Now().UTC()
	if old, ok := m.plugins[r.ID]; ok {
		r.InstalledAt = old.InstalledAt
	} else {
		r.InstalledAt = now
	}
	r.UpdatedAt = now
	m.plugins[r.ID] = r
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

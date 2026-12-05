package plugins

import (
	"bytes"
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
	// Interfaces returns all interface documents recorded across a plugin's
	// installed versions, in insertion order.
	Interfaces(ctx context.Context, plugin string) ([][]byte, error)
	// AddInterfaces records canonical interface documents for an installed
	// plugin, keeping earlier documents and skipping duplicates.
	AddInterfaces(ctx context.Context, plugin string, docs [][]byte) error
	// Save writes r and records docs together atomically, so an install or
	// upgrade never updates a plugin's record while losing its interface history.
	Save(ctx context.Context, r Record, docs [][]byte) error
}

// MemoryStore is a Store in memory, for tests.
type MemoryStore struct {
	mu         sync.Mutex
	plugins    map[string]Record
	keys       map[string][]byte
	interfaces map[string][][]byte
}

// NewMemoryStore makes an empty one.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{plugins: map[string]Record{}, keys: map[string][]byte{}, interfaces: map[string][][]byte{}}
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
	delete(m.interfaces, id)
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

func (m *MemoryStore) Interfaces(_ context.Context, plugin string) ([][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	src := m.interfaces[plugin]
	if len(src) == 0 {
		return nil, nil
	}
	out := make([][]byte, len(src))
	for i, d := range src {
		out[i] = bytes.Clone(d)
	}
	return out, nil
}

func (m *MemoryStore) AddInterfaces(_ context.Context, plugin string, docs [][]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addInterfacesLocked(plugin, docs)
	return nil
}

func (m *MemoryStore) addInterfacesLocked(plugin string, docs [][]byte) {
	if len(docs) == 0 {
		return
	}
	if m.interfaces == nil {
		m.interfaces = map[string][][]byte{}
	}
	seen := make(map[string]bool, len(m.interfaces[plugin]))
	for _, d := range m.interfaces[plugin] {
		seen[string(d)] = true
	}
	for _, d := range docs {
		if len(d) == 0 || seen[string(d)] {
			continue
		}
		seen[string(d)] = true
		m.interfaces[plugin] = append(m.interfaces[plugin], bytes.Clone(d))
	}
}

func (m *MemoryStore) Save(_ context.Context, r Record, docs [][]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.putLocked(r)
	m.addInterfacesLocked(r.ID, docs)
	return nil
}

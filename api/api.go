// Package api is what Rookery's domain needs from the platform: Go
// interfaces and the plain types they carry, and nothing else. The domain
// imports this package alone; platform/store implements it on Postgres,
// and cmd/rookery wires the two together. Fakes in the domain's tests
// implement it too, and apitest checks that both behave alike.
//
// Every method takes a context and returns quickly or fails: callers bound
// it with their own deadline.
package api

import (
	"context"
	"errors"
	"time"
)

// Errors every implementation returns, wrapped or not; test with errors.Is.
var (
	// ErrNotFound means the thing asked for does not exist.
	ErrNotFound = errors.New("not found")
	// ErrExists means a create or rename collides with what exists.
	ErrExists = errors.New("already exists")
	// ErrInvalid means the input breaks a rule the platform keeps.
	ErrInvalid = errors.New("invalid")
	// ErrClosed means the platform was closed.
	ErrClosed = errors.New("platform closed")
)

// Platform is the whole of what the domain uses, one part per concern, so
// a part can grow or move without touching the others.
type Platform interface {
	Hosts() Hosts
	Secrets() Secrets
	Settings() Settings
	HubLinks() HubLinks
	Grants() Grants
	Leader() Leader
	// Mesh is the overlay's addresses, certificates and invites.
	Mesh() Mesh
	// Changes is told of every change to the desired state of the hub's
	// document: hosts, hub links and grants, by this process or another.
	Changes() Changes
	// Facilities are jobs, leases, topics, events, notifications,
	// storage, access grants, the audit log and people.
	Facilities
	Close()
}

// Leader is the lock that makes one Rookery server of a database the
// leader. Only the leader holds the hub link (plan section 13).
type Leader interface {
	// Acquire waits until this process is the leader, or ctx ends.
	Acquire(ctx context.Context) (Lease, error)
}

// Lease is held leadership.
type Lease interface {
	// Lost is closed when leadership is gone: released, or the
	// connection that held it broke. The holder must stop acting as the
	// leader at once.
	Lost() <-chan struct{}
	// Release gives leadership up.
	Release()
}

// Changes tells of changes to the desired state.
type Changes interface {
	// Subscribe returns a channel that receives a value, coalesced, after
	// each change, until ctx ends.
	Subscribe(ctx context.Context) <-chan struct{}
}

// HostType is what Rookery does with a host.
type HostType string

// Host types.
const (
	HostManaged     HostType = "managed"
	HostNode        HostType = "node"
	HostWorkstation HostType = "workstation"
)

// Valid reports whether t is a known type.
func (t HostType) Valid() bool {
	switch t {
	case HostManaged, HostNode, HostWorkstation:
		return true
	}
	return false
}

// Host is a host's record.
type Host struct {
	ID              [16]byte // a UUIDv7
	Name            string
	Type            HostType
	Labels          map[string]string
	ProfileRevision uint64
	CreatedAt       time.Time
	LastSeenAt      *time.Time
}

// HostQuery selects hosts. Zero fields select everything.
type HostQuery struct {
	Text   string     // the name contains this
	Types  []HostType // one of these
	Labels map[string]string
	Limit  int    // at most this many; 0 is the implementation's default
	After  string // the name to start after, from HostPage.Next
}

// HostPage is a page of hosts by name.
type HostPage struct {
	Hosts []Host
	Next  string // "" on the last page
}

// Hosts are the hosts Rookery keeps.
type Hosts interface {
	List(ctx context.Context, q HostQuery) (HostPage, error)
	Get(ctx context.Context, id [16]byte) (Host, error)
	GetByName(ctx context.Context, name string) (Host, error)
	// Create adds a host. A zero ID or CreatedAt is filled in.
	Create(ctx context.Context, h Host) (Host, error)
	// Update gives a host a new name and labels; the other fields stay.
	// ErrExists when another host has the name.
	Update(ctx context.Context, h Host) (Host, error)
	Remove(ctx context.Context, id [16]byte) error
	// Seen records when hosts were last connected. A time only moves a
	// host's LastSeenAt forward; unknown hosts are skipped. It returns
	// how many hosts changed.
	Seen(ctx context.Context, seen map[[16]byte]time.Time) (int, error)
}

// Secrets are values sealed at rest under a key Rookery holds outside the
// database. A scope groups names, such as "hub" or a plugin's id.
type Secrets interface {
	Put(ctx context.Context, scope, name string, value []byte) error
	Get(ctx context.Context, scope, name string) ([]byte, error)
	Delete(ctx context.Context, scope, name string) error
	List(ctx context.Context, scope string) ([]string, error)
}

// Settings are the installation's settings, as JSON values by key.
type Settings interface {
	Get(ctx context.Context, key string) ([]byte, error)
	Set(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix string) (map[string][]byte, error)
}

// HubLink is a node's dial-in credential at the hub. The hub stores
// secrets by name and never changes one, so a new credential gets a new
// secret name.
type HubLink struct {
	Node       string // the node ID, such as "rookery" or "host.<hex>"
	SecretName string // the hub's name for the credential
	Credential []byte // sealed at rest
	CreatedAt  time.Time
}

// HubLinks are the dial-in credentials of the nodes Rookery registers.
type HubLinks interface {
	List(ctx context.Context) ([]HubLink, error)
	Get(ctx context.Context, node string) (HubLink, error)
	// Put adds or replaces a node's link.
	Put(ctx context.Context, l HubLink) error
	Remove(ctx context.Context, node string) error
}

// Grant is a level on facets at the hub: a principal ("user:…",
// "group:…", "node:…" or "*") gets view, use or manage on a facet name,
// "prefix.*" or "*".
type Grant struct {
	Principal string
	Facet     string
	Level     string
}

// Grants are the hub grants Rookery keeps besides the ones it computes.
type Grants interface {
	List(ctx context.Context) ([]Grant, error)
	Put(ctx context.Context, g Grant) error
	Remove(ctx context.Context, g Grant) error
}

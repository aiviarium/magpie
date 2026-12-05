// Package api is what the platform offers its callers: Go interfaces and
// the plain types they carry, and nothing else. platform/store implements it
// on Postgres, and fakes in tests implement it too; apitest checks that both
// behave alike.
//
// Every method takes a context and returns quickly or fails: callers bound
// it with their own deadline.
package api

import "errors"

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

// Platform is the platform's facilities and the means to close them. The
// platform keeps no hosts, hub links, hub grants, mesh or leader lock: those
// are Rookery's own state (rookery/rk).
type Platform interface {
	// Facilities are jobs, leases, topics, events, notifications,
	// storage, secrets, access grants, the audit log and people.
	Facilities
	Close()
}

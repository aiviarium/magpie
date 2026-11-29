package exthost

import (
	"crypto/rand"
	"encoding/base64"
	"slices"
	"sync"

	"github.com/aiviarium/rookery/platform/api"
)

// Grant is what a token stands for: the plugin and the permissions its
// manifest asks for, the person it serves ("" for none), for a job's
// attempt the run its progress and log go to, and whether it is an
// upgrade's migrateData, which may alter the plugin's collections.
type Grant struct {
	Plugin      string
	Permissions []string
	Principal   string
	Job         api.JobRun
	Migrating   bool
}

// Actor is the grant as the actor of the platform's facets.
func (g Grant) Actor() api.Actor {
	return api.Actor{Plugin: g.Plugin, Principal: g.Principal, Permissions: g.Permissions}
}

// Allows reports whether the plugin's manifest asks for a permission.
func (g Grant) Allows(p string) bool { return slices.Contains(g.Permissions, p) }

// Tokens are the tokens Rookery gives the extension host: one per active
// plugin, and one per call it relays to a plugin or job it runs. A token
// is 128 random bits; only the host's main thread holds it, never a
// plugin's worker. Rookery reads who a call from the host acts for from
// its token alone.
type Tokens struct {
	mu sync.Mutex
	m  map[string]Grant
}

// NewTokens makes an empty set.
func NewTokens() *Tokens { return &Tokens{m: map[string]Grant{}} }

// Issue makes a token for g; revoke ends it.
func (t *Tokens) Issue(g Grant) (token string, revoke func()) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	t.mu.Lock()
	t.m[token] = g
	t.mu.Unlock()
	return token, func() {
		t.mu.Lock()
		delete(t.m, token)
		t.mu.Unlock()
	}
}

// Resolve returns a token's grant.
func (t *Tokens) Resolve(token string) (Grant, bool) {
	if token == "" {
		return Grant{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	g, ok := t.m[token]
	return g, ok
}

// Clear ends every token, as when the host's session ends.
func (t *Tokens) Clear() {
	t.mu.Lock()
	clear(t.m)
	t.mu.Unlock()
}

// RevokePlugin ends every token of a plugin, as when it stops.
func (t *Tokens) RevokePlugin(plugin string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, g := range t.m {
		if g.Plugin == plugin {
			delete(t.m, k)
		}
	}
}

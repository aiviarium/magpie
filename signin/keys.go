package signin

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/aiviarium/magpie/seal"
)

// KeyLifetime is how long a signing key signs before the next replaces it.
const KeyLifetime = 90 * 24 * time.Hour

const keySeal = "magpie.signin.signing-key"

// signingKey is an ES256 key, both an op.SigningKey and, by publicKey,
// an op.Key of the JWKS.
type signingKey struct {
	id      string
	key     *ecdsa.PrivateKey
	created time.Time
}

func (k *signingKey) SignatureAlgorithm() jose.SignatureAlgorithm { return jose.ES256 }
func (k *signingKey) Key() any                                    { return k.key }
func (k *signingKey) ID() string                                  { return k.id }

type publicKey struct{ k *signingKey }

func (p publicKey) ID() string                         { return p.k.id }
func (p publicKey) Algorithm() jose.SignatureAlgorithm { return jose.ES256 }
func (p publicKey) Use() string                        { return "sig" }
func (p publicKey) Key() any                           { return &p.k.key.PublicKey }

// keyring holds the signing keys, sealed in the store: the newest signs,
// the one before stays in the JWKS until its tokens have expired.
type keyring struct {
	store *pgStore
	seal  *seal.Key
	mu    sync.RWMutex
	keys  []*signingKey // newest first
}

func (r *keyring) current() (op.SigningKey, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.keys) == 0 {
		return nil, errors.New("no signing key yet")
	}
	return r.keys[0], nil
}

func (r *keyring) public() []op.Key {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]op.Key, len(r.keys))
	for i, k := range r.keys {
		out[i] = publicKey{k}
	}
	return out
}

// rotate loads the keys, and makes a new one when there is none or the
// newest is older than KeyLifetime.
func (r *keyring) rotate(ctx context.Context, now time.Time) error {
	stored, err := r.store.SigningKeys(ctx)
	if err != nil {
		return err
	}
	if len(stored) == 0 || now.Sub(stored[0].CreatedAt) >= KeyLifetime {
		pk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return err
		}
		der, err := x509.MarshalECPrivateKey(pk)
		if err != nil {
			return err
		}
		id := make([]byte, 8)
		_, _ = rand.Read(id)
		k := storedKey{ID: hex.EncodeToString(id), Sealed: r.seal.Seal(der, keySeal), CreatedAt: now}
		// A key is dropped once its successor has signed for longer than
		// a token lives.
		if err := r.store.AddSigningKey(ctx, k, now.Add(-TokenLifetime-time.Minute)); err != nil {
			return err
		}
		if stored, err = r.store.SigningKeys(ctx); err != nil {
			return err
		}
	}
	keys := make([]*signingKey, 0, len(stored))
	for _, s := range stored {
		der, err := r.seal.Open(s.Sealed, keySeal)
		if err != nil {
			return err
		}
		pk, err := x509.ParseECPrivateKey(der)
		if err != nil {
			return err
		}
		keys = append(keys, &signingKey{id: s.ID, key: pk, created: s.CreatedAt})
	}
	r.mu.Lock()
	r.keys = keys
	r.mu.Unlock()
	return nil
}

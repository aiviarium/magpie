// Package seal encrypts values at rest: AES-256-GCM under a key that
// Rookery holds in a file outside the database. A sealed value names its
// key by a short id, so a later rekey can tell old values from new ones,
// and binds what it is (its table, scope and name) as associated data, so
// a sealed value copied to another row does not open.
package seal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// KeySize is the size of a key in bytes.
const KeySize = 32

const version = 1

// ErrOpen means a sealed value did not open: another key, another row, or
// damaged bytes.
var ErrOpen = errors.New("seal: the value does not open with this key")

// Key seals and opens values.
type Key struct {
	aead cipher.AEAD
	id   [4]byte
}

// NewKey returns a key from 32 bytes.
func NewKey(b []byte) (*Key, error) {
	if len(b) != KeySize {
		return nil, fmt.Errorf("seal: a key is %d bytes, not %d", KeySize, len(b))
	}
	blk, err := aes.NewCipher(b)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	k := &Key{aead: aead}
	sum := sha256.Sum256(append([]byte("rookery seal key id\x00"), b...))
	copy(k.id[:], sum[:4])
	return k, nil
}

// Generate returns a new random key as hex, for a key file.
func Generate() string {
	b := make([]byte, KeySize)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// ParseKey reads a key written as 64 hex digits.
func ParseKey(s string) (*Key, error) {
	b, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != KeySize {
		return nil, fmt.Errorf("seal: a key is %d hex digits", 2*KeySize)
	}
	return NewKey(b)
}

// LoadKey reads a key file. The file must not be readable by others.
func LoadKey(path string) (*Key, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("seal: the key file: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("seal: %s is readable by others (mode %v); run chmod 600 %s", path, fi.Mode().Perm(), path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k, err := ParseKey(string(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return k, nil
}

// ID is the key's short id, as hex.
func (k *Key) ID() string { return hex.EncodeToString(k.id[:]) }

// Seal encrypts value, bound to context (what the value is, such as
// "secrets/hub/link").
func (k *Key) Seal(value []byte, context string) []byte {
	nonce := make([]byte, k.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	out := make([]byte, 0, 1+len(k.id)+len(nonce)+len(value)+k.aead.Overhead())
	out = append(out, version)
	out = append(out, k.id[:]...)
	out = append(out, nonce...)
	return k.aead.Seal(out, nonce, value, k.ad(context))
}

// Open decrypts what Seal made with the same context.
func (k *Key) Open(sealed []byte, context string) ([]byte, error) {
	n := k.aead.NonceSize()
	if len(sealed) < 1+len(k.id)+n+k.aead.Overhead() || sealed[0] != version {
		return nil, ErrOpen
	}
	if string(sealed[1:1+len(k.id)]) != string(k.id[:]) {
		return nil, fmt.Errorf("%w (it was sealed under key %x, this is %s)", ErrOpen, sealed[1:1+len(k.id)], k.ID())
	}
	nonce := sealed[1+len(k.id) : 1+len(k.id)+n]
	v, err := k.aead.Open(nil, nonce, sealed[1+len(k.id)+n:], k.ad(context))
	if err != nil {
		return nil, ErrOpen
	}
	return v, nil
}

func (k *Key) ad(context string) []byte { return append([]byte{version}, context...) }

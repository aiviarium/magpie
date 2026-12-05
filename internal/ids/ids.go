// Package ids makes UUIDv7s and the opaque cursors of the platform's pages.
package ids

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"sync"
	"time"
)

var (
	mu   sync.Mutex
	last [16]byte
)

// New returns a UUIDv7 that sorts after every one made before in this
// process, so ids made in a row keep their order.
func New() [16]byte {
	var u [16]byte
	ms := uint64(time.Now().UnixMilli())
	binary.BigEndian.PutUint64(u[:8], ms<<16)
	_, _ = rand.Read(u[6:])
	u[6] = 0x70 | u[6]&0x0f
	u[8] = 0x80 | u[8]&0x3f
	mu.Lock()
	defer mu.Unlock()
	if string(u[:]) <= string(last[:]) {
		u = last
		for i := 15; i >= 9; i-- {
			u[i]++
			if u[i] != 0 {
				break
			}
		}
	}
	last = u
	return u
}

// Hex is an id's 32 hex digits.
func Hex(id [16]byte) string { return hex.EncodeToString(id[:]) }

// Parse reads 32 hex digits, or a UUID with dashes.
func Parse(s string) ([16]byte, bool) {
	var u [16]byte
	clean := make([]byte, 0, 32)
	for i := 0; i < len(s); i++ {
		if s[i] != '-' {
			clean = append(clean, s[i])
		}
	}
	if len(clean) != 32 {
		return u, false
	}
	if _, err := hex.Decode(u[:], clean); err != nil {
		return u, false
	}
	return u, true
}

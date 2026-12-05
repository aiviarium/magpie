package signin

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// argon2id with RFC 9106's second recommended parameters, in a PHC string
// so the parameters can rise later.
const (
	argonMemory  = 64 * 1024 // KiB
	argonTime    = 3
	argonThreads = 4
	argonKeyLen  = 32
)

// HashPassword returns the PHC string of a password's argon2id hash.
func HashPassword(password string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

// CheckPassword reports whether password matches a PHC string, using the
// parameters the string records.
func CheckPassword(phc, password string) bool {
	var v int
	var m, t uint32
	var p uint8
	parts := strings.Split(phc, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	if _, err := fmt.Sscanf(parts[2], "v=%d", &v); err != nil || v != argon2.Version {
		return false
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// dummyHash is checked for an unknown name, so the answer takes as long as
// for a wrong password.
var dummyHash = HashPassword("not anyone's password")

// CheckNewPassword applies the rules for a new password: 12 to 256
// characters, not the account's name or e-mail address.
func CheckNewPassword(password, name, email string) error {
	n := utf8.RuneCountInString(password)
	switch {
	case n < 12:
		return errors.New("a password needs at least 12 characters")
	case n > 256:
		return errors.New("a password has at most 256 characters")
	case strings.EqualFold(password, name) || email != "" && strings.EqualFold(password, email):
		return errors.New("a password can't be your name or e-mail address")
	}
	return nil
}

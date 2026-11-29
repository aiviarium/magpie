package rawsql

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/aiviarium/rookery/platform/api"
)

// MaxTag is the longest a role tag is.
const MaxTag = 12

// Names are the names of one plugin's raw SQL objects.
//
// rookery_x_<plugin> is the role (rookery_<tag>_x_<plugin> on a
// deployment with a role tag), x_<plugin> the schema the plugin owns,
// v_<plugin> the schema of read views over its collections and p_<plugin>
// the schema of the collection tables. In all of them - of the plugin id is
// written _.
type Names struct {
	Plugin     string
	Role       string
	RawSchema  string
	ViewSchema string
	DataSchema string
}

// NamesOf returns the names of a plugin. Roles are cluster-wide in
// Postgres, so two deployments (or two test databases) on one server would
// share rookery_x_<plugin>; a tag gives one deployment's roles a namespace
// of their own.
func NamesOf(plugin, tag string) (Names, error) {
	if err := CheckPlugin(plugin); err != nil {
		return Names{}, err
	}
	id := strings.ReplaceAll(plugin, "-", "_")
	role := "rookery_x_" + id
	if tag != "" {
		if err := CheckTag(tag); err != nil {
			return Names{}, err
		}
		role = "rookery_" + tag + "_x_" + id
	}
	return Names{Plugin: plugin, Role: role, RawSchema: "x_" + id, ViewSchema: "v_" + id, DataSchema: "p_" + id}, nil
}

// CheckPlugin checks a plugin id: 1 to 40 lower case letters, digits and
// -, starting with a letter.
func CheckPlugin(p string) error {
	ok := len(p) >= 1 && len(p) <= 40 && p[0] >= 'a' && p[0] <= 'z'
	for i := 0; ok && i < len(p); i++ {
		c := p[i]
		ok = (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
	}
	if !ok {
		return fmt.Errorf("%w: plugin id %q is not 1 to 40 lower case letters, digits and -, starting with a letter", api.ErrInvalid, p)
	}
	return nil
}

// CheckTag checks a role tag: 2 to 12 lower case letters and digits.
func CheckTag(t string) error {
	ok := len(t) >= 2 && len(t) <= MaxTag
	for i := 0; ok && i < len(t); i++ {
		ok = (t[i] >= 'a' && t[i] <= 'z') || (t[i] >= '0' && t[i] <= '9')
	}
	if !ok {
		return fmt.Errorf("%w: the role tag %q must be 2 to %d lower case letters and digits", api.ErrInvalid, t, MaxTag)
	}
	return nil
}

// QuoteIdent quotes an identifier.
func QuoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// Qualified is "schema"."name".
func Qualified(schema, name string) string { return QuoteIdent(schema) + "." + QuoteIdent(name) }

// quoteLiteral quotes text for the few places a statement cannot take a
// parameter (a comment, a password verifier). Only text without quotes,
// backslashes or control characters is accepted.
func quoteLiteral(s string) (string, error) {
	for _, r := range s {
		if r == '\'' || r == '\\' || r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("a literal in a utility statement holds a quote, a backslash or a control character")
		}
	}
	return "'" + s + "'", nil
}

// newPassword is 43 characters of A-Za-z0-9-_.
func newPassword() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

const scramIterations = 4096

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

// scramVerifier is the SCRAM-SHA-256 verifier of a password, so ALTER ROLE
// … PASSWORD carries the verifier and the plaintext never reaches the
// server's statement log.
func scramVerifier(password string, salt []byte) string {
	if salt == nil {
		salt = make([]byte, 16)
		_, _ = rand.Read(salt)
	}
	// PBKDF2-HMAC-SHA-256 with one output block.
	u := hmacSHA256([]byte(password), append(append([]byte{}, salt...), 0, 0, 0, 1))
	salted := append([]byte{}, u...)
	for i := 1; i < scramIterations; i++ {
		u = hmacSHA256([]byte(password), u)
		for j := range salted {
			salted[j] ^= u[j]
		}
	}
	clientKey := hmacSHA256(salted, []byte("Client Key"))
	stored := sha256.Sum256(clientKey)
	serverKey := hmacSHA256(salted, []byte("Server Key"))
	enc := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", scramIterations, enc(salt), enc(stored[:]), enc(serverKey))
}

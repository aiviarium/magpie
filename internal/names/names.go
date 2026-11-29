// Package names checks the names the platform keeps, so the store and its
// fake refuse the same ones.
package names

import (
	"fmt"
	"strings"

	"github.com/aiviarium/rookery/platform/api"
)

// Rune reports whether r is a lowercase letter, a digit, or one of extra.
func Rune(r rune, extra string) bool {
	return r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune(extra, r)
}

// Group checks a group's name: lowercase letters, digits, - and _, up to
// 63.
func Group(name string) error {
	if name == "" || len(name) > 63 {
		return fmt.Errorf("a group's name is 1 to 63 characters: %w", api.ErrInvalid)
	}
	for _, r := range name {
		if !Rune(r, "-_") {
			return fmt.Errorf("group name %q: use lowercase letters, digits, - and _: %w", name, api.ErrInvalid)
		}
	}
	return nil
}

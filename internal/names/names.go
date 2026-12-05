// Package names checks the names the platform keeps, so the store and its
// fake refuse the same ones.
package names

import (
	"fmt"
	"regexp"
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

// pluginID is a plugin's id as Rookery's plugin.json names it.
var pluginID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

// PluginID checks a plugin's id in a principal plugin:<id>: lowercase
// letters, digits and -, starting with a letter, at most 40 long, and not
// "rookery".
func PluginID(id string) error {
	if !pluginID.MatchString(id) || id == "rookery" {
		return fmt.Errorf("plugin id %q: lowercase letters, digits and -, starting with a letter: %w", id, api.ErrInvalid)
	}
	return nil
}

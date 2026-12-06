// Package backups names and lists Magpie's backup archives: one file per
// backup in a folder, magpie-backup-<UTC time>.tar.gz.
package backups

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// Prefix and Suffix name an archive.
	Prefix, Suffix = "magpie-backup-", ".tar.gz"
	// Stamp is the UTC time in that name.
	Stamp = "20060102T150405Z"
)

// Info is one archive in the backups folder.
type Info struct {
	Name      string
	Size      int64
	CreatedAt time.Time
}

// Name is the archive's file name for a time.
func Name(at time.Time) string { return Prefix + at.UTC().Format(Stamp) + Suffix }

// List answers the backups in dir, newest first. A dir that is not there
// has none.
func List(dir string) ([]Info, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, e := range ents {
		if e.IsDir() || !strings.HasPrefix(e.Name(), Prefix) || !strings.HasSuffix(e.Name(), Suffix) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return nil, err
		}
		at := fi.ModTime().UTC()
		if t, err := time.Parse(Stamp, strings.TrimSuffix(strings.TrimPrefix(e.Name(), Prefix), Suffix)); err == nil {
			at = t
		}
		out = append(out, Info{Name: e.Name(), Size: fi.Size(), CreatedAt: at})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Name > out[j].Name
	})
	return out, nil
}

// Path is a backup's file in dir.
func Path(dir, name string) string { return filepath.Join(dir, name) }

// Valid reports whether name is a backup's own file name,
// magpie-backup-<UTC time>.tar.gz, with no folder in it.
func Valid(name string) bool {
	return name == filepath.Base(name) && strings.HasPrefix(name, Prefix) && strings.HasSuffix(name, Suffix)
}

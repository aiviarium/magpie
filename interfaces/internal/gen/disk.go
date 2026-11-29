package gen

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// Read returns the files in Dirs under root and the TypeScript files, by
// path relative to root.
func Read(root string) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, dir := range Dirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if e.IsDir() {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			out[filepath.ToSlash(rel)] = b
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for _, p := range []string{SDKFile, ConsoleFile} {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[p] = b
	}
	return out, nil
}

// Stale returns the paths that differ between the generated files and
// those on disk: changed, missing or left over.
func Stale(want, have map[string][]byte) []string {
	var out []string
	for p, b := range want {
		if h, ok := have[p]; !ok || !bytes.Equal(h, b) {
			out = append(out, p)
		}
	}
	for p := range have {
		if _, ok := want[p]; !ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// Write makes the files on disk under root match want.
func Write(root string, want, have map[string][]byte) error {
	for _, p := range Stale(want, have) {
		full := filepath.Join(root, filepath.FromSlash(p))
		b, ok := want[p]
		if !ok {
			if err := os.Remove(full); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

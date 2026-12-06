//go:build !unix

package store

import "os"

// lockFile does nothing: Magpie's server runs on unix systems, and the
// other systems build the program for its CLI.
func lockFile(string) (*os.File, error) { return nil, nil }

func unlockFile(*os.File) {}

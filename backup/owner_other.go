//go:build !unix

package backup

// keepOwner does nothing where files have no Unix owner.
func keepOwner(path, like string) {}

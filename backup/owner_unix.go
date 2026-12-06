//go:build unix

package backup

import (
	"os"
	"syscall"
)

// keepOwner gives path the owner of like, for a file the magpie account
// must read. It does nothing when it cannot: a restore that is not root
// has no other owner to give.
func keepOwner(path, like string) {
	fi, err := os.Stat(like)
	if err != nil {
		return
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	_ = os.Chown(path, int(st.Uid), int(st.Gid))
}

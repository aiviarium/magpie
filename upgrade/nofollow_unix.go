//go:build unix

package upgrade

import "syscall"

const noFollow = syscall.O_NOFOLLOW

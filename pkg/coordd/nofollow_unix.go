//go:build !windows

package coordd

import "syscall"

func openNoFollowFlag() int { return syscall.O_NOFOLLOW }

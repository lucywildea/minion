//go:build !windows

package config

import (
	"os"
	"syscall"
)

// inodeOf returns the inode number of fi. /proc/locks identifies a lock by
// device and inode; the inode alone is enough here because it is compared
// only against locks the kernel reports for that exact file.
func inodeOf(fi os.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Ino), true
}

//go:build !windows

package config

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// fileID returns the device and inode of fi. /proc/locks identifies a lock
// by device AND inode; comparing the inode alone can match a different
// filesystem's file that happens to share the number.
func fileID(fi os.FileInfo) (dev, ino uint64, ok bool) {
	st, isStat := fi.Sys().(*syscall.Stat_t)
	if !isStat {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}

// deviceNumbers splits a device id into the major/minor pair /proc/locks
// prints in hexadecimal.
func deviceNumbers(dev uint64) (major, minor uint64) {
	d := int64(dev)
	return uint64(unix.Major(uint64(d))), uint64(unix.Minor(uint64(d)))
}

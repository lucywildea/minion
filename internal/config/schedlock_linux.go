//go:build linux

package config

import (
	"os"
	"syscall"
)

// LockScheduler takes an exclusive advisory scheduler lock, blocking until
// it is free. The returned func releases it; releasing is also automatic
// when the process exits, so early os.Exit paths cannot leak the lock.
func LockScheduler() (func(), error) {
	f, err := os.OpenFile(SchedLockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return func() {}, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return func() {}, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

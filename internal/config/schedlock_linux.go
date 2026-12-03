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
	unlock, acquired, err := lockSchedulerImpl(true)
	if err != nil || !acquired {
		return unlock, err
	}
	return unlock, nil
}

// TryLockScheduler attempts a non-blocking exclusive scheduler lock.
// Returns acquired=false when another process currently holds the lock
// (a legitimate flag-write + boot transition: reconcile must simply
// stand down for that window). err != nil means the lock file itself
// could not be opened — coordination is impossible; callers must warn
// loudly and then proceed on probe evidence alone.
func TryLockScheduler() (unlock func(), acquired bool, err error) {
	return lockSchedulerImpl(false)
}

// lockSchedulerImpl opens the lock file and takes LOCK_EX, blocking or
// non-blocking per the flag. acquired=false (with err=nil) means another
// process holds the lock right now.
func lockSchedulerImpl(block bool) (unlock func(), acquired bool, err error) {
	f, err := os.OpenFile(SchedLockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return func() {}, false, err
	}
	how := syscall.LOCK_EX
	if !block {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		if !block && (err == syscall.EWOULDBLOCK || err == syscall.EAGAIN) {
			return func() {}, false, nil // held by another process
		}
		return func() {}, false, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, true, nil
}

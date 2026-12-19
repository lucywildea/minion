//go:build !windows

package config

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// lockPathImpl opens the lock file and takes LOCK_EX, blocking or
// non-blocking per the flag. acquired=false (with err=nil) means another
// process holds the lock right now. err != nil means the lock file itself
// could not be opened — coordination is impossible.
func lockPathImpl(path string, block bool) (unlock func(), acquired bool, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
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

// LockScheduler takes an exclusive advisory scheduler lock, blocking until
// it is free. The returned func releases it; releasing is also automatic
// when the process exits, so early os.Exit paths cannot leak the lock.
func LockScheduler() (func(), error) {
	unlock, acquired, err := lockPathImpl(SchedLockPath, true)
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
	return lockPathImpl(SchedLockPath, false)
}

// TryAcquireDaemonLock attempts a non-blocking exclusive hold of the
// master's lifetime lock. acquired=false means a scheduler already owns
// this state directory. The caller must hold the returned unlock for the
// entire process lifetime (callers on the daemon path simply never call
// it; the kernel releases the flock when the holder dies).
// daemonLockHandle anchors the master's lifetime lock: the unlock closure
// (which owns the *os.File) is retained in a package variable for the
// daemon's entire process lifetime, so the runtime's file finalizer can
// never close the descriptor and silently drop the flock while the master
// is still running.
//
// probeLockFree observes the lock file WITHOUT creating it. Round-10
// review finding: the old probes opened with O_CREATE, so a plain read
// manufactured the very artifact a later read treated as proof that a
// daemon had once claimed the directory — enough to dismantle a live
// legacy daemon's schedule. A flock can only be held through an open
// file description, so an absent file is genuinely free; an unopenable
// file (directory, permission wall) is uncertainty, which callers must
// treat as held, never as free.
func probeLockFree(path string) (free, uncertain bool) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, false
		}
		return false, true
	}
	defer func() { _ = f.Close() }()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return true, false
	}
	if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
		return false, false
	}
	return false, true
}

// DaemonLockOwned reports the DEFINITE grade of "held": the lock probe
// answered "no". An unopenable lock path is uncertainty, not ownership:
// boot paths answer that uncertainty with their own refusal.
func DaemonLockOwned() bool {
	free, uncertain := probeLockFree(DaemonLockPath)
	if uncertain {
		return false
	}
	return !free
}

// DaemonOwnerProven and DaemonVerifiedDead live in daemon_probe.go so every
// platform shares one classification rule.

func TryAcquireDaemonLock() (bool, error) {
	unlock, acquired, err := lockPathImpl(DaemonLockPath, false)
	if err != nil || !acquired {
		return false, err
	}
	daemonLockHandle = unlock // anchored for the acquirer's process lifetime
	return true, nil
}

// ReleaseDaemonLock drops the lifetime lock early — used by the normal
// idle shutdown so the next activating writer sees no serving owner.
func ReleaseDaemonLock() bool {
	if daemonLockHandle == nil {
		return false
	}
	daemonLockHandle()
	daemonLockHandle = nil
	return true
}

// DaemonLockHeld reports whether some live process currently owns the
// master's lifetime lock. The kernel drops a flock when its holder dies,
// so this answers "is a scheduler alive" even when the PID file is
// missing, unreadable, or stale.
func DaemonLockHeld() bool {
	free, uncertain := probeLockFree(DaemonLockPath)
	if uncertain {
		// The path exists but cannot be opened/probed (a directory, a
		// permission wall). That is uncertainty about ownership, never
		// evidence of freedom: a live holder may still exist. Count it
		// as held so no consumer mistakes unknown for free.
		return true
	}
	return !free
}

// LockSchedulerFile takes the blocking exclusive scheduler lock and
// returns the locked file handle itself. The lock is held by the open
// file description, not the process: handing the same description to a
// spawned child (ExtraFiles duplicates it) and closing only the parent's
// duplicate transfers ownership WITHOUT an instant in which no process
// holds the fence. The child closes its duplicate at its readiness point.
func LockSchedulerFile() (*os.File, error) {
	f, err := os.OpenFile(SchedLockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// TryLockSchedulerFile is the non-blocking variant: (nil, false, nil)
// means another process holds the fence right now.
func TryLockSchedulerFile() (*os.File, bool, error) {
	f, err := os.OpenFile(SchedLockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return nil, false, nil
		}
		return nil, false, err
	}
	return f, true, nil
}

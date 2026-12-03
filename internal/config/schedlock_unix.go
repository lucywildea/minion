//go:build !windows

package config

import (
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
// DaemonOwnerProven reports evidence that a scheduler is provably serving
// this state directory right now: the lifetime lock is held by a live
// process, or the probe classifies the recorded process as Alive. A present
// PID file on a probe-Unsupported platform is deliberately NOT proof — it
// cannot be evidence to skip a boot or refuse an explicit start.
func DaemonOwnerProven() bool {
	return DaemonLockHeld() || ProbeDaemonState() == DaemonProbeAlive
}

// DaemonVerifiedDead reports that no lock is held and the recorded process
// is provably dead. Only this classification may authorize destructive
// repair (flipping schedules Down, clearing job rows) in ANY consumer —
// CLI reconcile, in-lock re-reconcile and the TUI all use this one rule.
func DaemonVerifiedDead() bool {
	return !DaemonLockHeld() && ProbeDaemonState() == DaemonProbeConfirmedDead
}

func TryAcquireDaemonLock() (bool, error) {
	unlock, acquired, err := lockPathImpl(DaemonLockPath, false)
	if err != nil || !acquired {
		return false, err
	}
	daemonLockHandle = unlock // anchored for the acquirer's process lifetime
	return true, nil
}

// DaemonLockHeld reports whether some live process currently owns the
// master's lifetime lock. The kernel drops a flock when its holder dies,
// so this answers "is a scheduler alive" even when the PID file is
// missing, unreadable, or stale.
func DaemonLockHeld() bool {
	unlock, acquired, err := lockPathImpl(DaemonLockPath, false)
	if err != nil {
		return false
	}
	if unlock != nil {
		unlock() // release our probe hold; the free/hold verdict stands
	}
	return !acquired
}

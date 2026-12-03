//go:build windows

package config

// Windows has no usable flock (the probe there reports Unsupported and
// cannot classify anything), so scheduler coordination is unavailable and
// the daemon lifetime lock degrades to the PID-file-based guard that this
// platform has always had. acquired=true mirrors "nothing holds the
// lock"; DaemonLockHeld=false and the classification helpers force every
// consumer onto probe-based fallbacks — an unproven owner can never skip
// a boot or refuse an explicit start.
func LockScheduler() (func(), error) { return func() {}, nil }

func TryLockScheduler() (func(), bool, error) { return func() {}, true, nil }

func TryAcquireDaemonLock() (bool, error) {
	daemonLockHandle = func() {}
	return true, nil
}

func DaemonLockHeld() bool { return false }

func DaemonOwnerProven() bool { return ProbeDaemonState() == DaemonProbeAlive }

func DaemonVerifiedDead() bool { return ProbeDaemonState() == DaemonProbeConfirmedDead }

package config

import "path/filepath"

// SchedLockPath guards the window between writing schedule flags and the
// scheduler daemon becoming observable in the PID file. Every path that
// writes minion flags (up, TUI toggles) and the reconcile itself hold this
// lock briefly, so a concurrent reconcile can never clear a freshly written
// flag while the daemon it legitimizes is still booting.
var SchedLockPath string

// AckPath records a "this scheduler booted" handshake written by the
// daemon child once its store is initialized, consumed by the parent that
// spawned it. Readiness is anchored to the parent's own child process, so
// a concurrent writer's records can never satisfy it.
var AckPath string

// DaemonLockPath is held exclusively for the master's entire lifetime:
// exactly one scheduler may own a state directory. The kernel releases
// this flock when the holder dies (even SIGKILL), so a missing or
// unreadable PID file can never allow a second master.
var DaemonLockPath string

func init() {
	SchedLockPath = filepath.Join(GlobalConfigDir, "sched.lock")
	AckPath = filepath.Join(GlobalConfigDir, "scheduler.ack")
	DaemonLockPath = filepath.Join(GlobalConfigDir, "daemon.lock")
}

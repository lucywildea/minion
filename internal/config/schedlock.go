package config

import "path/filepath"

// SchedLockPath guards the window between writing schedule flags and the
// scheduler daemon becoming observable in the PID file. Every path that
// writes minion flags (up, TUI toggles) and the reconcile itself hold this
// lock briefly, so a concurrent reconcile can never clear a freshly written
// flag while the daemon it legitimizes is still booting.
var SchedLockPath string

// AckPath records a "this scheduler booted" handshake written by the
// daemon child at startup and consumed by the parent that spawned it, so
// readiness does not depend on catching a possibly sub-100ms pid-file
// lifetime or on trusting a foreign instance's record.
var AckPath string

func init() {
	SchedLockPath = filepath.Join(GlobalConfigDir, "sched.lock")
	AckPath = filepath.Join(GlobalConfigDir, "scheduler.ack")
}

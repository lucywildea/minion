package config

import "path/filepath"

// SchedLockPath guards the window between writing schedule flags and the
// scheduler daemon becoming observable in the PID file. Every path that
// writes minion flags (up, TUI toggles) and the reconcile itself hold this
// lock briefly, so a concurrent reconcile can never clear a freshly written
// flag while the daemon it legitimizes is still booting.
var SchedLockPath string

func init() {
	SchedLockPath = filepath.Join(GlobalConfigDir, "sched.lock")
}

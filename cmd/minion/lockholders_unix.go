//go:build !windows

package minion

import "minion/internal/config"

// lockHolderPids returns the pids that own an exclusive flock on the
// daemon lock file. nil means "unknown" — no procfs, or the file could not
// be stat'ed — and callers fall back to weaker evidence. The comparison
// (device + inode + exclusive mode) lives in one place so the TUI, the CLI
// and the identity probe can never disagree.
func lockHolderPids() []int {
	pids, known := config.LockHolderPids(config.DaemonLockPath)
	if !known {
		return nil
	}
	return pids
}

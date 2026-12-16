//go:build !windows

package minion

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"minion/internal/config"
)

// lockHolderPids returns the pids that own a lock on the daemon lock
// file per /proc/locks (linux). nil means "unknown" — no procfs, or the
// file could not be stat'ed — and callers fall back to weaker evidence.
func lockHolderPids() []int {
	raw, err := os.ReadFile(filepath.Join(config.ProcRoot(), "locks"))
	if err != nil {
		return nil
	}
	fi, err := os.Stat(config.DaemonLockPath)
	if err != nil {
		return nil
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	var pids []int
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		// <id>: FLOCK ADVISORY WRITE <pid> <maj>:<min>:<inode> <start> <end>
		if len(f) < 6 || (f[1] != "FLOCK" && f[1] != "OFDLCK") {
			continue
		}
		parts := strings.Split(f[5], ":")
		if len(parts) != 3 {
			continue
		}
		ino, perr := strconv.ParseUint(parts[2], 10, 64)
		if perr != nil || ino != uint64(st.Ino) {
			continue
		}
		pid, perr := strconv.Atoi(f[4])
		if perr == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

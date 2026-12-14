//go:build !windows

package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// DaemonTerminationPending reports that the recorded daemon has a
// SIGTERM pending but has not acted on it yet (a stalled or late signal
// handler). Queueing work onto such a process strands it when the signal
// finally lands, so writers wait for the pending exit before deciding.
func DaemonTerminationPending() bool {
	raw, err := os.ReadFile(PIDPath)
	if err != nil {
		return false
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return false
	}
	pid, perr := strconv.Atoi(fields[0])
	if perr != nil || pid <= 0 {
		return false
	}
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return false // no procfs (darwin) or process gone: nothing pending
	}
	bit := uint64(1) << (uint(syscall.SIGTERM) - 1)
	for _, line := range strings.Split(string(status), "\n") {
		if !strings.HasPrefix(line, "SigPnd:") && !strings.HasPrefix(line, "ShdPnd:") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		mask, merr := strconv.ParseUint(f[1], 16, 64)
		if merr == nil && mask&bit != 0 {
			return true
		}
	}
	return false
}

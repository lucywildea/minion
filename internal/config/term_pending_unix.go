//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// TerminationPendingFor reports whether pid has a termination signal
// (SIGTERM or SIGINT — both of which the daemon handles) already queued
// but not yet acted on. Readiness must ask this about the CHILD IT SPAWNED,
// never about a mutable PID file: the record can be rewritten or removed
// while the actual child is doomed (reviewer: SIGINT and
// SIGTERM-after-unlink both passed readiness).
func TerminationPendingFor(pid int) bool {
	if pid <= 0 {
		return false
	}
	status, err := os.ReadFile(filepath.Join(ProcRoot(), strconv.Itoa(pid), "status"))
	if err != nil {
		return false // no procfs (darwin) or process gone: nothing pending
	}
	mask := uint64(1) << (uint(syscall.SIGTERM) - 1)
	mask |= uint64(1) << (uint(syscall.SIGINT) - 1)
	for _, line := range strings.Split(string(status), "\n") {
		if !strings.HasPrefix(line, "SigPnd:") && !strings.HasPrefix(line, "ShdPnd:") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		pending, merr := strconv.ParseUint(f[1], 16, 64)
		if merr == nil && pending&mask != 0 {
			return true
		}
	}
	return false
}

// DaemonTerminationPending reports that the recorded daemon has a
// termination signal pending but has not acted on it yet (a stalled or
// late signal handler). Queueing work onto such a process strands it when
// the signal finally lands, so writers wait for the pending exit.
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
	return TerminationPendingFor(pid)
}

package config

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// DaemonProbe classifies the scheduler daemon from the PID file.
type DaemonProbe int

const (
	// DaemonProbeAlive: the PID file maps to a live minion binary.
	DaemonProbeAlive DaemonProbe = iota
	// DaemonProbeConfirmedDead: positive evidence the scheduler is gone —
	// the recorded PID maps to a vanished process or to a program that is
	// not a minion binary.
	DaemonProbeConfirmedDead
	// DaemonProbeUncertain: the PID file is missing, unreadable, or
	// unparsable; the platform cannot classify (Windows Signal(0) is
	// EWINDOWed for every probe). Uncertainty must never be treated as
	// dead.
	DaemonProbeUncertain
)

// probeProcessIsMinion reports whether the process behind pid is actually a
// minion. On Linux we read /proc/<pid>/comm: a stale PID file whose number
// was reused by a different program must not fake a running daemon.
func probeProcessIsMinion(pid int) bool {
	if pid <= 0 {
		return false
	}
	comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return false // vanished, or readable by root only: not proven minion
	}
	return strings.HasPrefix(strings.TrimSpace(string(comm)), "minion")
}

func ProbeDaemonState() DaemonProbe {
	pidBytes, err := os.ReadFile(PIDPath)
	if err != nil {
		return DaemonProbeUncertain
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if perr != nil || pid <= 0 {
		return DaemonProbeUncertain
	}
	process, ferr := os.FindProcess(pid)
	if ferr != nil {
		// Linux FindProcess always succeeds; on other platforms a failure
		// means the process is gone.
		if runtime.GOOS == "linux" {
			return DaemonProbeUncertain
		}
		return DaemonProbeConfirmedDead
	}
	if serr := process.Signal(syscall.Signal(0)); serr != nil {
		if runtime.GOOS == "windows" {
			return DaemonProbeUncertain // EWINDOWed: cannot classify
		}
		return DaemonProbeConfirmedDead // process is gone
	}
	if runtime.GOOS == "linux" && !probeProcessIsMinion(pid) {
		return DaemonProbeConfirmedDead // foreign process reused the PID
	}
	return DaemonProbeAlive
}

// DaemonRunning reports whether the scheduler daemon can be proven alive.
func DaemonRunning() bool {
	return ProbeDaemonState() == DaemonProbeAlive
}

package config

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// DaemonProbe classifies the scheduler daemon for this state directory.
type DaemonProbe int

const (
	// DaemonProbeAlive: the PID file matches a live process we can prove
	// owns this scheduler ( Linux: recorded PID + recorded /proc start
	// time both match ).
	DaemonProbeAlive DaemonProbe = iota
	// DaemonProbeConfirmedDead: positive evidence the scheduler is gone —
	// the process behind the recorded PID is vanished, a zombie, or the
	// PID was reused by a process with a different start time. Legacy PID
	// records also confirm death when the recorded PID is gone.
	DaemonProbeConfirmedDead
	// DaemonProbeUncertain: the PID file is missing, unreadable, or
	// unparsable, or the platform cannot classify. Uncertainty must never
	// authorize clearing schedules or starting a competing daemon.
	DaemonProbeUncertain
	// DaemonProbeUnsupported: the platform has no usable probe at all
	// (Windows: Process.Signal returns EWINDOWS for signal 0 for every
	// probe). Reconcile is a no-op there.
	DaemonProbeUnsupported
)

// PIDFilePresent reports whether a PID file exists at all, regardless of
// whether it can be read or parsed.
func PIDFilePresent() bool {
	_, err := os.Stat(PIDPath)
	return err == nil
}

// procBootTime reads the recorded start time of /proc/<pid>/stat alongside
// its state char, handling the comm field embedded inside parentheses.
// status distinguishes a genuinely absent process from a transient read or
// parse failure: only absence may classify as confirmed death.
func procBootTime(pid int) (state byte, bootTime string, status procStatus) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, "", procGone
		}
		return 0, "", procReadError
	}
	s := string(raw)
	close := strings.LastIndex(s, ")")
	if close < 0 || close+2 >= len(s) {
		return 0, "", procReadError
	}
	fields := strings.Fields(s[close+2:])
	if len(fields) < 20 || len(fields[0]) == 0 {
		return 0, "", procReadError
	}
	return fields[0][0], fields[19], procOK
}

type procStatus int

const (
	procOK procStatus = iota
	procGone
	procReadError
)

func probeDaemonStateLinux() DaemonProbe {
	pidBytes, err := os.ReadFile(PIDPath)
	if err != nil {
		return DaemonProbeUncertain
	}
	fields := strings.Fields(string(pidBytes))
	if len(fields) == 0 || len(fields) > 2 {
		return DaemonProbeUncertain
	}
	pid, perr := strconv.Atoi(fields[0])
	if perr != nil || pid <= 0 {
		return DaemonProbeUncertain
	}

	state, bootTime, status := procBootTime(pid)
	switch status {
	case procGone:
		// Vanished between reading the file and probing: confirmed dead.
		return DaemonProbeConfirmedDead
	case procReadError:
		// A read/parse failure is not evidence of anything: uncertain.
		return DaemonProbeUncertain
	}
	if state == 'Z' {
		// Unreaped corpse: not a runnable scheduler.
		return DaemonProbeConfirmedDead
	}
	if len(fields) == 2 {
		if _, err := strconv.ParseUint(fields[1], 10, 64); err != nil {
			// Malformed start-time token: the record is unusable, which
			// is uncertainty — not proof of a dead or reused PID.
			return DaemonProbeUncertain
		}
		if bootTime != fields[1] {
			// PID reused by a different process instance.
			return DaemonProbeConfirmedDead
		}
		return DaemonProbeAlive
	}

	// Legacy PID-only record: fall back to liveness of the recorded PID.
	// The binary name is not a criterion (a renamed daemon is still ours).
	// A live foreign PID keeps the record unfalsified: conservative.
	process, ferr := os.FindProcess(pid)
	if ferr != nil || process.Signal(syscall.Signal(0)) != nil {
		return DaemonProbeConfirmedDead
	}
	return DaemonProbeAlive
}

func probeDaemonStateSignal() DaemonProbe {
	pidBytes, err := os.ReadFile(PIDPath)
	if err != nil {
		return DaemonProbeUncertain
	}
	fields := strings.Fields(string(pidBytes))
	if len(fields) == 0 || len(fields) > 2 {
		return DaemonProbeUncertain
	}
	pid, perr := strconv.Atoi(fields[0])
	if perr != nil || pid <= 0 {
		return DaemonProbeUncertain
	}
	process, ferr := os.FindProcess(pid)
	if ferr != nil {
		return DaemonProbeConfirmedDead
	}
	if serr := process.Signal(syscall.Signal(0)); serr != nil {
		return DaemonProbeConfirmedDead
	}
	return DaemonProbeAlive
}

// ProbeDaemonState classifies the daemon recorded in the PID file.
// Linux verifies ownership via the recorded boot time; darwin falls back
// to a liveness signal; windows cannot classify at all.
func ProbeDaemonState() DaemonProbe {
	switch runtime.GOOS {
	case "linux":
		return probeDaemonStateLinux()
	case "windows":
		return DaemonProbeUnsupported
	default:
		return probeDaemonStateSignal()
	}
}

// daemonLockHandle anchors the master's lifetime lock on platforms with a
// functioning flock: the unlock closure (which owns the *os.File) is kept
// reachable for the acquirer's whole process lifetime, so the runtime's
// file finalizer can never close the descriptor and silently drop the
// flock while the master is still running. Platform stubs may set a no-op.
var daemonLockHandle func()

// VerifyRecordOwnership reports whether the recorded pid+bootTime pair
// still names the same live process instance: the process exists (or the
// platform cannot classify), its boot time matches the record, and it is
// not a zombie. On probe-limited platforms (Unsupported) a present PID
// file keeps the record unfalsified. Callers that must NOT signal an
// unrelated process (down) treat everything but true as refusal.
func VerifyRecordOwnership(pid int, recordedBootTime string) bool {
	state, bt, status := procBootTime(pid)
	switch status {
	case procGone:
		return false
	case procReadError:
		return recordedBootTime == "" // legacy pid-only: cannot falsify
	}
	if state == 'Z' {
		return false
	}
	if recordedBootTime == "" {
		return true // pid-only legacy record: signal-based check elsewhere
	}
	if _, err := strconv.ParseUint(recordedBootTime, 10, 64); err != nil {
		return false // malformed record: never signal on a guess
	}
	return bt == recordedBootTime
}

// DaemonRunning reports whether a scheduler is believed to be running for
// this state directory. The master's lifetime lock is the most reliable
// signal: the kernel releases it only when the holder dies, so a held
// lock means a live scheduler even if the PID file is lost or unreadable.
// Without it, fall back to the probe: Alive counts as running; on
// Unsupported platforms a present PID file does too (false "Up" beats
// wrongly killing schedules, and treating that as not-running would
// spawn a second master over a live one).
func DaemonRunning() bool {
	if DaemonLockHeld() {
		return true
	}
	state := ProbeDaemonState()
	if state == DaemonProbeAlive {
		return true
	}
	if state == DaemonProbeUnsupported && PIDFilePresent() {
		return true
	}
	return false
}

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

// ProbeProcessPID classifies one specific process, independent of any PID
// file: Alive (present, not zombie), ConfirmedDead (gone/zombie), or
// Unsupported when the platform has no usable per-process probe.
func ProbeProcessPID(pid int) DaemonProbe {
	state, _, status := procBootTime(pid)
	switch status {
	case procGone:
		return DaemonProbeConfirmedDead
	case procReadError:
		return DaemonProbeUnsupported
	}
	if state == 'Z' {
		return DaemonProbeConfirmedDead
	}
	return DaemonProbeAlive
}

// daemonDoneAck reports whether the ack file currently published by this
// state directory carries the ` done` marker — a daemon that finished (or
// is finishing) a normal empty-fleet exit. Such a process must never count
// as a serving owner, even while its OS resources are still draining.
func daemonDoneAck() bool {
	// Stat before read: the ack path can be anything a hostile or broken
	// environment leaves there (a FIFO would block ReadFile forever, a
	// directory errors). Only a regular file's content is evidence.
	if fi, err := os.Stat(AckPath); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	b, err := os.ReadFile(AckPath)
	if err != nil {
		return false
	}
	f := strings.Fields(string(b))
	return len(f) > 0 && f[len(f)-1] == "done"
}

// DaemonOwnerProven reports evidence that a scheduler is provably serving
// this state directory right now: the lifetime lock is held by a live
// process, or the probe classifies the recorded process as Alive — and no
// finished idle-exit ack is published. A present PID file on a
// probe-Unsupported platform is deliberately NOT proof: it cannot be
// evidence to skip a boot or refuse an explicit start.
func DaemonOwnerProven() bool {
	if daemonDoneAck() {
		return false
	}
	return DaemonLockHeld() || ProbeDaemonState() == DaemonProbeAlive
}

// DaemonVerifiedDead reports that no lock is held and the recorded process
// is provably dead. Only this classification may authorize destructive
// repair (flipping schedules Down, clearing job rows) in ANY consumer —
// CLI reconcile, in-lock re-reconcile and the TUI all use this one rule.
func DaemonVerifiedDead() bool {
	return !DaemonLockHeld() && ProbeDaemonState() == DaemonProbeConfirmedDead
}

// VerifiedDeadState narrows the daemon probe to the ONLY classification
// that may authorize destructive repair: ConfirmedDead requires BOTH the
// lifetime lock to be free AND the probe to classify the recorded process
// dead. Everything weaker — including a probe that says dead while a live
// process still holds the lock, or an unreadable record — is Uncertain.
func VerifiedDeadState() DaemonProbe {
	if DaemonVerifiedDead() {
		return DaemonProbeConfirmedDead
	}
	return DaemonProbeUncertain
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

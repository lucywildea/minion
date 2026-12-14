package config

import (
	"fmt"
	"os"
	"path/filepath"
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
// AckPresent reports whether a boot-handshake file exists in the state
// directory. Our daemon always publishes one at boot; legacy-version
// state dirs have none — the distinction that separates "our daemon is
// gone" from "an unknown older daemon may still be running".
func AckPresent() bool {
	_, err := os.Stat(AckPath)
	return err == nil
}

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
			// Distinguish "this pid is gone" from "the proc filesystem
			// is unusable here": if the same read fails for OUR OWN
			// pid, absence is an environment fact, not process
			// evidence. Only a readable self record licenses procGone.
			if pid != os.Getpid() {
				if _, _, selfStatus := procBootTime(os.Getpid()); selfStatus == procGone {
					return 0, "", procReadError
				}
			}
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
	grade, _ := ProbeProcessPIDGrade(pid)
	return grade
}

// ProbeProcessPIDGrade classifies one process and reports whether the
// answer is DEFINITIVE: true when it came from a procfs-style table that
// sees zombies and never answers "alive" for a corpse; false when it
// came from a bare liveness signal, which answers success for an
// unreaped zombie and for processes we may not signal. A caller deciding
// "is this process SERVING" must never trust a non-definitive Alive on
// its own — it must corroborate with ownership evidence (the lifetime
// lock) that the holder still holds.
func ProbeProcessPIDGrade(pid int) (grade DaemonProbe, definitive bool) {
	state, _, status := procBootTime(pid)
	switch status {
	case procGone:
		return DaemonProbeConfirmedDead, true
	case procReadError:
		return probePIDSignal(pid), false
	}
	if state == 'Z' {
		return DaemonProbeConfirmedDead, true
	}
	return DaemonProbeAlive, true
}

// probePIDSignal classifies a pid without procfs: signal 0 answers
// liveness on unix platforms (Linux and Darwin alike). Where the
// platform refuses the probe entirely, the answer stays Unsupported —
// never "dead": absence of a probe is not evidence of absence.
func probePIDSignal(pid int) DaemonProbe {
	process, err := os.FindProcess(pid)
	if err != nil {
		return DaemonProbeConfirmedDead
	}
	err = process.Signal(syscall.Signal(0))
	if err == nil {
		return DaemonProbeAlive
	}
	msg := err.Error()
	if strings.Contains(msg, "not supported") {
		return DaemonProbeUnsupported
	}
	if strings.Contains(msg, "permission") || strings.Contains(msg, "operation not permitted") {
		// Alive but not ours to signal.
		return DaemonProbeAlive
	}
	return DaemonProbeConfirmedDead
}

// ackRecord parses the boot-handshake record: "<pid> <bootTime> <token>"
// with an optional trailing "done". Only a regular file is evidence; the
// ack path can be anything a hostile or broken environment leaves there
// (a FIFO would block ReadFile forever, a directory errors).
func ackRecord() (pid int, fields []string, done bool, ok bool) {
	if fi, err := os.Stat(AckPath); err != nil || !fi.Mode().IsRegular() {
		return 0, nil, false, false
	}
	b, err := os.ReadFile(AckPath)
	if err != nil {
		return 0, nil, false, false
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, nil, false, false
	}
	p, perr := strconv.Atoi(f[0])
	if perr != nil || p <= 0 {
		return 0, f, false, false
	}
	return p, f, f[len(f)-1] == "done", true
}

// ackDescribesCurrentRecord reports whether the ack's generation (its
// recorded pid) matches the CURRENT pid record. A historical ack from an
// earlier generation — e.g. one left behind before a legacy daemon was
// started by an older binary — describes nobody now and must never veto
// present ownership or authorize destructive repair.
func ackDescribesCurrentRecord(ackPid int) bool {
	raw, err := os.ReadFile(PIDPath)
	if err != nil {
		// No pid record: nobody to disagree with; the ack is the only
		// generation evidence the directory has.
		return true
	}
	f := strings.Fields(string(raw))
	if len(f) == 0 {
		return true
	}
	rp, perr := strconv.Atoi(f[0])
	if perr != nil || rp <= 0 {
		return true
	}
	return rp == ackPid
}

// bootAckPresent reports a CURRENT-generation boot handshake (not a done
// marker): our daemon claimed this directory in the present generation.
func bootAckPresent() bool {
	pid, _, done, ok := ackRecord()
	if !ok || done {
		return false
	}
	return ackDescribesCurrentRecord(pid)
}

// lockFileEvidence reports that OUR daemon ever claimed this state
// directory: only our daemon creates the lifetime lock file, and it
// persists after death.
func lockFileEvidence() bool {
	_, err := os.Stat(DaemonLockPath)
	return err == nil
}

// daemonDoneAck reports whether the ack carries a ` done` marker THAT
// DESCRIBES THE CURRENT GENERATION — a daemon that finished (or is
// finishing) a normal empty-fleet exit. A historical done marker from an
// earlier generation must not count: it would let an old ack veto a live
// legacy daemon or be mistaken for evidence about the present one.
func daemonDoneAck() bool {
	pid, _, done, ok := ackRecord()
	if !ok || !done {
		return false
	}
	return ackDescribesCurrentRecord(pid)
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
	if DaemonLockOwned() {
		return true
	}
	// The probe says Alive — but a bare liveness signal answers success
	// for an UNREAPED ZOMBIE (round-10 review finding). Ownership is
	// only proven when the recorded pid's answer is definitive (a
	// procfs-backed read that sees zombies and verifies the recorded
	// boot time): a signal-only platform's Alive proves nothing without
	// the lifetime lock.
	if ProbeDaemonState() != DaemonProbeAlive {
		return false
	}
	raw, err := os.ReadFile(PIDPath)
	if err != nil {
		return false
	}
	fields := strings.Fields(string(raw))
	// A pid-only record (no boot time) cannot bind identity by itself:
	// any live pid answers "alive" (reviewer's bare-reused case — the
	// record named an unrelated live process). Accept it only when that
	// live process is recognizably a Minion binary (pre-boot-time daemons
	// wrote pid-only records and must keep being adopted); a foreign or
	// unreadable process stays unproven, and boot paths refuse.
	pid, perr := strconv.Atoi(fields[0])
	if perr != nil || pid <= 0 {
		return false
	}
	if len(fields) < 2 {
		return processLooksLikeMinion(pid)
	}
	grade, definitive := ProbeProcessPIDGrade(pid)
	return grade == DaemonProbeAlive && definitive
}

// processLooksLikeMinion reports whether the live process's executable is
// recognizably a Minion binary. Used ONLY to vet pid-only legacy records,
// whose format cannot bind identity: adopting an unrelated live process
// would silently strand every flag written for it.
func processLooksLikeMinion(pid int) bool {
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(filepath.Base(exe)), "minion")
}

// DaemonGenerationGoneForBoot reports evidence that a previous generation
// of OUR scheduler is gone — sufficient to clear its state immediately
// BEFORE SPAWNING a scheduler (never for read-only commands: a live
// legacy daemon can share such a directory invisibly, so reads stay
// conservative). True when the recorded process is provably dead, or when
// no record exists but our daemon-only artifacts (the lifetime lock and a
// boot handshake) prove a dead generation once served here.
func DaemonGenerationGoneForBoot() bool {
	if VerifiedDeadState() == DaemonProbeConfirmedDead {
		return true
	}
	if PIDFilePresent() {
		return false
	}
	return AckPresent() && lockFileExists()
}

// DaemonShutdownIntent reports that the recorded daemon has DECLARED its
// death: its acknowledgment file carries this generation's pid with the
// shutting-down state written at SIGTERM entry. A signal-pending sample
// can miss a signal the runtime already consumed; this marker persists
// until the process exits, closing that window for every adopter.
func DaemonShutdownIntent() bool {
	pid, fields, _, ok := ackRecord()
	if !ok || len(fields) == 0 || fields[len(fields)-1] != "shutting-down" {
		return false
	}
	return ackDescribesCurrentRecord(pid)
}

// DaemonDying reports that the recorded daemon is on its way out: a
// SIGTERM is pending (not yet handled) or its shutdown intent is on
// record. No writer may queue work onto, adopt, or hand flags to such a
// process — it will never tick again.
func DaemonDying() bool {
	return DaemonTerminationPending() || DaemonShutdownIntent()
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
	// NOTE: no lock-file evidence here. Probing opens the lock path with
	// O_CREATE, so "the file exists" can be manufactured by our OWN probe
	// on a previous run — the next reconcile would then read that file as
	// proof a daemon once existed and erase a live legacy schedule. Only
	// a boot ack (written by a daemon, never by a probe) or a record that
	// names a provably dead process authorizes repair.
	if DaemonLockHeld() {
		return DaemonProbeUncertain
	}
	switch ProbeDaemonState() {
	case DaemonProbeConfirmedDead:
		return DaemonProbeConfirmedDead
	case DaemonProbeUnsupported:
		// Platforms without a per-process probe: the lifetime lock path
		// there is only ever STAT-ed, never created by a probe, so its
		// existence is genuine evidence that a master once claimed this
		// directory and is gone.
		if !PIDFilePresent() && lockFileExists() {
			return DaemonProbeConfirmedDead
		}
	case DaemonProbeUncertain:
		// An absent PID file is ambiguous: an older-version daemon holds
		// no lifetime lock and writes no ack, so it can be serving
		// invisibly right now — and a DEAD generation's boot ack can sit
		// in the same directory (reviewer's legacy-ack case: repairing on
		// that ack alone dismantled a live legacy daemon's schedule).
		// Without a PID record that is provably dead, the ack proves only
		// that SOME generation once booted, never that none is serving:
		// stay Uncertain. Crash recovery is unaffected — a crashed daemon
		// leaves its PID record, and that record's confirmed death is the
		// authorization.
	}
	return DaemonProbeUncertain
}

// lockFileExists reports the lifetime lock path exists WITHOUT opening
// it: opening probes create the file on unix, and a probe-created file
// must never become evidence. Only stat-only platforms consult this.
func lockFileExists() bool {
	_, err := os.Stat(DaemonLockPath)
	return err == nil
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
// this state directory. The master's lifetime lock is the primary signal:
// the kernel releases it only when the holder dies, so a held lock means a
// live scheduler even if the PID file is lost or unreadable. A probe
// classification of Alive also counts. A present PID file on a
// probe-Unsupported platform does NOT: the file outlives every crash, and
// treating it as a running master strands one-shot runs forever. The
// lifetime lock — a kernel mutex on Windows — is the authority there.
func DaemonRunning() bool {
	if DaemonLockOwned() {
		return true
	}
	return ProbeDaemonState() == DaemonProbeAlive
}

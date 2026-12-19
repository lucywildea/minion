package config

import (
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
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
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
// process, or a legacy (record-less) daemon is holding this directory's
// database while running a serving subcommand. A present PID file on a
// probe-Unsupported platform is deliberately NOT proof: it cannot be
// evidence to skip a boot or refuse an explicit start.
func DaemonOwnerProven() bool {
	if daemonDoneAck() {
		return false
	}
	// The lifetime lock is the kernel's own answer: exactly one process
	// can hold it, and it is released only when that process dies. The
	// /proc/locks fallback keeps that answer available when the lock file
	// itself cannot be opened (a permission wall).
	if lifetimeLockHeld() {
		return true
	}
	// A legacy daemon (a release that predates the lifetime lock) is
	// recognisable by the files it holds, not by its name or HOME.
	if scanHomeServers() == HomeScanServer {
		return true
	}
	// No procfs: descriptor ownership cannot be observed, so a live
	// recorded pid is the strongest evidence this platform offers.
	if !procfsAvailable() && PIDFilePresent() && ProbeDaemonState() == DaemonProbeAlive {
		return true
	}
	return false
}

// DaemonAckPID reports the pid named by the current boot handshake, if a
// readable one exists. Where procfs is unavailable this is the only
// owner-specific evidence that a PID record belongs to a real scheduler
// generation of THIS installation.
func DaemonAckPID() (int, bool) {
	pid, _, _, ok := ackRecord()
	if !ok {
		return 0, false
	}
	return pid, true
}

// DaemonAckGeneration returns the pid and boot token of the generation that
// last published an acknowledgment. Empty token means an older binary.
func DaemonAckGeneration() (pid int, token string, ok bool) {
	pid, fields, _, ok := ackRecord()
	if !ok {
		return 0, "", false
	}
	if len(fields) >= 3 {
		return pid, fields[1], true
	}
	return pid, "", true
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
	if !DaemonTerminationPending() && !DaemonShutdownIntent() {
		return false
	}
	// A signal or shutdown ack describes a death IN PROGRESS only while
	// the generation it names still exists. A shutting-down ack outlives
	// its writer; once that generation is gone it must stop vetoing the
	// next activation (reviewer: the last schedule could never be turned
	// back on).
	if DaemonLockHeld() || DaemonOwnerProven() {
		return true
	}
	return scanHomeServers() == HomeScanServer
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
	// Evidence policy: a provably dead PID record authorizes repair on its
	// own; with NO record, our own artifacts (a boot ack and/or the
	// lifetime lock — probes are non-creating, so neither can be
	// manufactured by a plain read) authorize a boot-time clear ONLY while
	// no Minion process is actually serving this home. Live-process
	// evidence outranks artifacts, and a bare directory stays Uncertain.
	if DaemonLockHeld() {
		return DaemonProbeUncertain
	}
	switch ProbeDaemonState() {
	case DaemonProbeConfirmedDead:
		return DaemonProbeConfirmedDead
	}
	// No provable record: with OUR artifacts present (boot ack and/or the
	// non-creating-probe lifetime lock) a boot may clear a dead
	// generation's remains — but ONLY while no Minion process is serving
	// this home. Live-process evidence outranks artifacts; a bare
	// directory (no artifacts at all) stays Uncertain.
	if !PIDFilePresent() && (AckPresent() || lockFileExists()) {
		switch scanHomeServers() {
		case HomeScanNoServer:
			// Artifacts with a conclusive absence of any server for
			// this home: a dead generation's remains, safe to clear.
			return DaemonProbeConfirmedDead
		case HomeScanServer:
			// A serving scheduler exists: never destructive.
		case HomeScanInconclusive:
			// Cannot prove absence: never destructive.
		}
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
	if ProbeDaemonState() == DaemonProbeAlive {
		return true
	}
	// A record-less daemon (legacy) serving THIS state directory is
	// running even though nothing on disk proves it: work queued for it
	// must wait for its claim instead of racing a second master onto the
	// directory. Gated on the record being ABSENT: a present (even stale)
	// record is the probe's business, and scanning /proc on every poll of
	// the claim window is not free.
	return !PIDFilePresent() && scanHomeServers() == HomeScanServer
}

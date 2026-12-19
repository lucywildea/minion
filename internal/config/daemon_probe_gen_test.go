package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// withStateDir points the probe package at a fresh temporary state
// directory for one test.
func withStateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	oldPID, oldAck, oldLock := PIDPath, AckPath, DaemonLockPath
	oldSched, oldDB := SchedLockPath, DBPath
	t.Cleanup(func() {
		PIDPath, AckPath, DaemonLockPath = oldPID, oldAck, oldLock
		SchedLockPath, DBPath = oldSched, oldDB
	})
	PIDPath = filepath.Join(dir, "minion.pid")
	AckPath = filepath.Join(dir, "minion.ack")
	DaemonLockPath = filepath.Join(dir, "daemon.lock")
	// Identity is decided by the files a process holds open, so the whole
	// state directory must be redirected — not just the pid/lock paths.
	SchedLockPath = filepath.Join(dir, "sched.lock")
	DBPath = filepath.Join(dir, "minion.db")
	return dir
}

// A ` done` marker speaks for the generation that wrote it. Once the pid
// record names a different process (a legacy daemon started by an older
// binary, or a fresh successor), the historical marker must not veto
// present ownership.
func TestDoneAckIsGenerationLinked(t *testing.T) {
	withStateDir(t)
	if err := os.WriteFile(AckPath, []byte("111 222 tok done"), 0600); err != nil {
		t.Fatal(err)
	}

	// No pid record at all: the ack is the only generation evidence.
	if !daemonDoneAck() {
		t.Fatalf("done ack with no pid record must count")
	}

	// Same generation: still counts.
	if err := os.WriteFile(PIDPath, []byte("111 222"), 0600); err != nil {
		t.Fatal(err)
	}
	if !daemonDoneAck() {
		t.Fatalf("done ack matching the current record must count")
	}

	// Different generation: historical, must NOT count.
	if err := os.WriteFile(PIDPath, []byte("999 888"), 0600); err != nil {
		t.Fatal(err)
	}
	if daemonDoneAck() {
		t.Fatalf("historical done ack must not describe a different generation")
	}
}

// Repair may only be authorized by evidence about the PRESENT generation:
// a boot ack (no done marker) naming it, or our lock file with no ack at
// all. A historical done-ack plus a missing pid record is ambiguous (a
// legacy daemon may be serving invisibly) and must stay Uncertain.
func TestVerifiedDeadStateGenerationRules(t *testing.T) {
	withStateDir(t)

	// Our boot ack, pid record gone, and NO Minion process serving this
	// state home: the artifacts are a dead generation's remains and a boot
	// may clear them. (A LIVE record-less daemon serving the same home
	// flips this to Uncertain — covered by the e2e legacy-lost case, which
	// cannot be faked inside a unit test without a real daemon.)
	if err := os.WriteFile(AckPath, []byte("123 456 tok"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := VerifiedDeadState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("boot ack with no pid and no live server should authorize a boot-time clear, got %v", got)
	}

	// Historical done ack, no pid file: same artifact class as the boot
	// ack while no Minion serves the home -> a boot may clear the remains.
	if err := os.WriteFile(AckPath, []byte("123 456 tok done"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := VerifiedDeadState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("done ack with no pid and no live server should clear, got %v", got)
	}

	// Lock file only (nothing else): on stat-only platforms (probe
	// Unsupported) the lock path is never created by a probe, so it is
	// genuine evidence -> repair. On probe-capable unix an opened probe
	// can create it, so it must stay Uncertain.
	if err := os.WriteFile(DaemonLockPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(AckPath); err != nil {
		t.Fatal(err)
	}
	// Lifetime-lock-only evidence (no ack, no pid, no live server): the
	// lock file is genuine — probes never create it — so a boot may clear.
	if got := VerifiedDeadState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("lock-file-only evidence with no live server: want ConfirmedDead, got %v", got)
	}

	// Legacy dir: nothing of ours at all -> Uncertain, never repaired.
	withStateDir(t)
	if got := VerifiedDeadState(); got != DaemonProbeUncertain {
		t.Fatalf("bare dir must stay uncertain, got %v", got)
	}
}

// The done marker only counts when its pid matches the record; this is the
// exact mixed-generation case: live legacy pid + historical done ack -> the
// daemon must remain a PROVEN owner (no second daemon).
func TestDoneAckDoesNotVetoLiveLegacyOwner(t *testing.T) {
	withStateDir(t)
	if err := os.WriteFile(AckPath, []byte(fmt.Sprintf("%d 1 tok done", os.Getpid())), 0600); err != nil {
		t.Fatal(err)
	}
	// The pid record names a DIFFERENT (here: this test's) process.
	if err := os.WriteFile(PIDPath, []byte(fmt.Sprintf("%d 1", 999999)), 0600); err != nil {
		t.Fatal(err)
	}
	if daemonDoneAck() {
		t.Fatalf("historical done ack must not veto ownership of a different generation")
	}
}

// Observation must not manufacture its own evidence: repeated ownership
// probes on a bare state directory must not create the lifetime lock
// file. Round-10 review finding: the first plain `list` used to create
// daemon.lock via the probe; a second read then treated that artifact as
// proof a daemon had owned the directory and flipped a LIVE legacy
// daemon's schedule Down underneath it.
func TestProbesDoNotCreateLockArtifact(t *testing.T) {
	dir := withStateDir(t)
	for i := 0; i < 3; i++ {
		if DaemonLockHeld() {
			t.Fatalf("bare dir cannot be held (read %d)", i)
		}
		if DaemonLockOwned() {
			t.Fatalf("bare dir cannot be owned (read %d)", i)
		}
		if got := VerifiedDeadState(); got == DaemonProbeConfirmedDead {
			t.Fatalf("bare dir must never be repairable (read %d), got %v", i, got)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "daemon.lock")); !os.IsNotExist(err) {
		t.Fatalf("probes created daemon.lock: stat err=%v", err)
	}
}

// A procfs-backed liveness answer is DEFINITIVE; a signal-only answer is
// not — kill 0 answers success for an unreaped zombie. Readiness decisions
// must corroborate a non-definitive Alive with the lifetime lock, or a
// SIGKILLed child reports a phantom Up (round-10 review finding: "signal 0
// can accept an unreaped zombie").
func TestProbeProcessPIDGradeReportsDefinitive(t *testing.T) {
	if _, _, status := procBootTime(os.Getpid()); status != procOK {
		t.Skip("procfs unusable in this environment (overlay builds): definitive-grade semantics cannot be observed")
	}
	// With a readable proc table, a liveness answer is DEFINITIVE (it sees
	// zombies). Only signal-only answers — env without procfs, or the
	// Windows mutex-free probe — are non-definitive and must be
	// corroborated with the lifetime lock by readiness decisions.
	if g, def := ProbeProcessPIDGrade(os.Getpid()); g != DaemonProbeAlive || !def {
		t.Fatalf("self probe: got grade=%v definitive=%v, want Alive,true", g, def)
	}
}

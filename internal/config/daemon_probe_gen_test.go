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
	t.Cleanup(func() { PIDPath, AckPath, DaemonLockPath = oldPID, oldAck, oldLock })
	PIDPath = filepath.Join(dir, "minion.pid")
	AckPath = filepath.Join(dir, "minion.ack")
	DaemonLockPath = filepath.Join(dir, "daemon.lock")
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

	// Our boot ack, pid record gone: our generation crashed -> repair.
	if err := os.WriteFile(AckPath, []byte("123 456 tok"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := VerifiedDeadState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("boot ack should authorize repair, got %v", got)
	}

	// Historical done ack, no pid file, no lock file: ambiguous -> Uncertain.
	if err := os.WriteFile(AckPath, []byte("123 456 tok done"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := VerifiedDeadState(); got != DaemonProbeUncertain {
		t.Fatalf("historical done ack must not authorize repair, got %v", got)
	}

	// Lock file only (our daemon claimed this dir), nothing else: repair.
	if err := os.WriteFile(DaemonLockPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(AckPath); err != nil {
		t.Fatal(err)
	}
	if got := VerifiedDeadState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("lock-file evidence should authorize repair, got %v", got)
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

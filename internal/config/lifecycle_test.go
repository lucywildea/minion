package config

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// startSleeper spawns a long-lived /bin/sh (a real schedulable process the
// test can observe through /proc) and returns its pid.
func startSleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "sleep 30")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn process: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// TestDaemonLockHandleSurvivesGC proves the master's lifetime lock cannot
// be dropped by the runtime's file finalizer: the unlock closure (and the
// *os.File it owns) stays reachable through the package-level handle, so
// even forced garbage collection leaves the flock held.
func TestDaemonLockHandleSurvivesGC(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows stub has no real flock to preserve")
	}
	oldDaemon := DaemonLockPath
	t.Cleanup(func() { DaemonLockPath = oldDaemon })
	DaemonLockPath = t.TempDir() + "/daemon.gc.lock"

	held, err := TryAcquireDaemonLock()
	if err != nil || !held {
		t.Fatalf("acquire: %v", err)
	}
	for i := 0; i < 5; i++ {
		runtime.GC()
	}
	if !DaemonLockHeld() {
		t.Fatal("flock dropped after forced GC: lifetime handle was not retained")
	}
}

func procBootTimeOf(t *testing.T, pid int) string {
	t.Helper()
	_, boot, status := procBootTime(pid)
	if status != procOK {
		t.Fatalf("procBootTime pid=%d status=%d", pid, status)
	}
	return boot
}

func TestProbeTriState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("probe is Unsupported on Windows")
	}
	requireProcfs(t)
	oldPID := PIDPath
	oldLock := DaemonLockPath
	t.Cleanup(func() { PIDPath, DaemonLockPath = oldPID, oldLock })
	pidF := t.TempDir() + "/scheduler.pid"
	lockF := t.TempDir() + "/scheduler.lock"
	PIDPath = pidF
	DaemonLockPath = lockF

	child := startSleeper(t)
	boot := procBootTimeOf(t, child.Process.Pid)

	// Alive: fresh record + process present.
	if err := os.WriteFile(pidF, []byte(fmt.Sprintf("%d %s", child.Process.Pid, boot)), 0644); err != nil {
		t.Fatal(err)
	}
	if got := ProbeDaemonState(); got != DaemonProbeAlive {
		t.Fatalf("want Alive, got %d", got)
	}

	// ConfirmedDead: pid record naming a reused pid (mismatched boot time).
	if err := os.WriteFile(pidF, []byte(fmt.Sprintf("%d 999999", child.Process.Pid)), 0644); err != nil {
		t.Fatal(err)
	}
	if got := ProbeDaemonState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("want ConfirmedDead for boot mismatch, got %d", got)
	}

	// Uncertain: a malformed token is not evidence.
	if err := os.WriteFile(pidF, []byte(fmt.Sprintf("%d not-a-boot-time", child.Process.Pid)), 0644); err != nil {
		t.Fatal(err)
	}
	if got := ProbeDaemonState(); got != DaemonProbeUncertain {
		t.Fatalf("want Uncertain for malformed record, got %d", got)
	}

	// ConfirmedDead: vanished process (a pid far from any real allocation).
	if err := os.WriteFile(pidF, []byte("2147483646 1"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := ProbeDaemonState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("want ConfirmedDead for vanished pid, got %d", got)
	}
}

func TestVerifyRecordOwnership(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("probe is Unsupported on Windows")
	}
	requireProcfs(t)
	child := startSleeper(t)
	boot := procBootTimeOf(t, child.Process.Pid)

	if !VerifyRecordOwnership(child.Process.Pid, boot) {
		t.Fatal("matching record must verify as owner")
	}
	if VerifyRecordOwnership(child.Process.Pid, "1") {
		t.Fatal("mismatched boot time must not verify")
	}
	if VerifyRecordOwnership(2147483646, boot) {
		t.Fatal("vanished pid must not verify")
	}
	if !VerifyRecordOwnership(child.Process.Pid, "") {
		t.Fatal("legacy pid-only record stays un-falsified")
	}
}

func TestSchedulerLockSemantics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows stub cannot express flock contention or kernel release on death")
	}
	oldLock := SchedLockPath
	oldDaemon := DaemonLockPath
	t.Cleanup(func() { SchedLockPath, DaemonLockPath = oldLock, oldDaemon })
	SchedLockPath = t.TempDir() + "/sched.lock"
	DaemonLockPath = t.TempDir() + "/daemon.lock"

	unlock, acquired, err := TryLockScheduler()
	if err != nil || !acquired {
		t.Fatalf("first try must acquire: %v", err)
	}
	// A second contender must NOT acquire while held...
	if _, acquired2, _ := TryLockScheduler(); acquired2 {
		t.Fatal("held lock must not be reacquired")
	}
	unlock()
	// ...but a fresh try succeeds after release.
	u2, acquired3, err := TryLockScheduler()
	if err != nil || !acquired3 {
		t.Fatalf("released lock must be reacquirable: %v", err)
	}
	u2()

	// Daemon lifetime lock held by this process is visible to probes.
	if DaemonLockHeld() {
		t.Fatal("nobody holds the daemon lock yet")
	}
	held, err := TryAcquireDaemonLock()
	if err != nil || !held {
		t.Fatalf("daemon lock must be acquirable: %v", err)
	}
	if !DaemonLockHeld() {
		t.Fatal("held daemon lock must be visible")
	}

	// The kernel drops the flock when the holder dies — simulate with a
	// child process that acquires then exits. Wait until the child
	// provably holds it; each probe releases its own hold (an unreleased
	// probe would block the flock child forever and hang this test).
	SchedLockPath = t.TempDir() + "/sched2.lock"
	holder := exec.Command("/usr/bin/flock", "-x", SchedLockPath, "-c", "sleep 1")
	if err := holder.Start(); err != nil {
		t.Skipf("flock helper unavailable: %v", err)
	}
	t.Cleanup(func() {
		_ = holder.Process.Kill()
		_ = holder.Wait()
	})
	deadline := time.Now().Add(3 * time.Second)
	for {
		probeUnlock, acquired, _ := TryLockScheduler()
		if probeUnlock != nil {
			probeUnlock() // never leak a probe hold
		}
		if !acquired {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := holder.Wait(); err != nil {
		t.Logf("holder exit: %v", err)
	}
	if _, acquired, _ := TryLockScheduler(); !acquired {
		t.Fatal("lock must be free after holder exit (kernel releases flock on death)")
	}
}

func TestDaemonRunningLockVisible(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("probe is Unsupported on Windows")
	}
	oldPID := PIDPath
	oldLock := DaemonLockPath
	oldSched := SchedLockPath
	oldDB := DBPath
	t.Cleanup(func() { PIDPath, DaemonLockPath, SchedLockPath, DBPath = oldPID, oldLock, oldSched, oldDB })
	dir := t.TempDir()
	PIDPath = dir + "/scheduler.pid"
	DaemonLockPath = dir + "/daemon.lock"
	// Identity is decided by the files a process holds open: redirect the
	// whole state directory so the scan cannot observe the developer's own
	// installation.
	SchedLockPath = dir + "/sched.lock"
	DBPath = dir + "/minion.db"

	// Nothing at all: not running.
	if DaemonRunning() {
		t.Fatal("empty state must not count as running")
	}

	// Lock held even WITHOUT a readable PID file: running.
	held, _ := TryAcquireDaemonLock()
	if !held {
		t.Fatal("lock acquire")
	}
	if !DaemonRunning() {
		t.Fatal("held daemon lock means running even with a dead pid file")
	}

	// Windows-shaped fallback: no probe, present PID file.
	child := startSleeper(t)
	if err := os.WriteFile(PIDPath, []byte(strings.TrimSpace(fmt.Sprint(child.Process.Pid))), 0644); err != nil {
		t.Fatal(err)
	}
	if !PIDFilePresent() {
		t.Fatal("pid file must be present")
	}
}

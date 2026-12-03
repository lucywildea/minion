package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

func setTestPIDPath(t *testing.T, path string) {
	t.Helper()
	old := PIDPath
	PIDPath = path
	t.Cleanup(func() { PIDPath = old })
}

func TestProbeDaemonStateClassifiesFromPIDFile(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("probe classification is fully reliable on linux only")
	}

	dir := t.TempDir()
	setTestPIDPath(t, filepath.Join(dir, "minion.pid"))

	// Missing file: uncertain, never "dead".
	if got := ProbeDaemonState(); got != DaemonProbeUncertain {
		t.Fatalf("missing pid file: want uncertain, got %d", got)
	}

	// Garbage content: uncertain.
	if err := os.WriteFile(PIDPath, []byte("not-a-pid"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ProbeDaemonState(); got != DaemonProbeUncertain {
		t.Fatalf("garbage pid file: want uncertain, got %d", got)
	}

	// Provable corpse: far-out pid that maps to nothing.
	if err := os.WriteFile(PIDPath, []byte("99999999"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ProbeDaemonState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("dead pid: want confirmed dead, got %d", got)
	}
}

func TestProbeDaemonStateForeignAndOwnedProcesses(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("comm check is linux-only")
	}

	dir := t.TempDir()
	pids := t.TempDir()

	foreign := exec.Command("sleep", "60")
	if err := foreign.Start(); err != nil {
		t.Skipf("cannot start sleep: %v", err)
	}
	defer func() { _ = foreign.Process.Kill(); _, _ = foreign.Process.Wait() }()

	if err := os.WriteFile(filepath.Join(pids, "foreign.pid"), []byte(strconv.Itoa(foreign.Process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(pids, "foreign.pid")
	setTestPIDPath(t, pidPath)
	if got := ProbeDaemonState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("foreign process: want confirmed dead, got %d", got)
	}

	fake := filepath.Join(dir, "minion")
	if out, err := exec.Command("cp", "/usr/bin/sleep", fake).CombinedOutput(); err != nil {
		t.Skipf("cannot copy sleep: %v: %s", err, out)
	}
	daemon := exec.Command(fake, "60")
	if err := daemon.Start(); err != nil {
		t.Skipf("cannot start fake minion: %v", err)
	}
	defer func() { _ = daemon.Process.Kill(); _, _ = daemon.Process.Wait() }()

	if err := os.WriteFile(PIDPath, []byte(strconv.Itoa(daemon.Process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ProbeDaemonState(); got != DaemonProbeAlive {
		t.Fatalf("process named 'minion': want alive, got %d", got)
	}
}

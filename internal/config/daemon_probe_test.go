package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func setTestPIDPath(t *testing.T, path string) {
	t.Helper()
	old := PIDPath
	PIDPath = path
	t.Cleanup(func() { PIDPath = old })
}

func writePIDFile(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(PIDPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// bootTimeOf returns the /proc start time of a live process.
func bootTimeOf(t *testing.T, pid int) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("boot-time ownership is linux-only")
	}
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		t.Fatalf("cannot read /proc stat for pid %d: %v", pid, err)
	}
	s := string(raw)
	close := strings.LastIndex(s, ")")
	if close < 0 || close+2 >= len(s) {
		t.Fatalf("unexpected /proc stat layout for pid %d", pid)
	}
	fields := strings.Fields(s[close+2:])
	if len(fields) < 20 {
		t.Fatalf("unexpected /proc stat fields for pid %d", pid)
	}
	return fields[19]
}

func TestProbeDaemonStateClassifiesFromPIDFile(t *testing.T) {
	// The overlay builds that simulate other platforms compile with
	// GOOS=linux but switch the probe's own dispatch; skip whenever the
	// EFFECTIVE probe is unsupported, not just when GOOS says so.
	if runtime.GOOS != "linux" || ProbeDaemonState() == DaemonProbeUnsupported {
		t.Skip("probe classification is fully reliable on linux only")
	}

	dir := t.TempDir()
	setTestPIDPath(t, filepath.Join(dir, "minion.pid"))

	// Missing file: uncertain, never "dead".
	if got := ProbeDaemonState(); got != DaemonProbeUncertain {
		t.Fatalf("missing pid file: want uncertain, got %d", got)
	}

	// Garbage content: uncertain.
	writePIDFile(t, "not-a-pid")
	if got := ProbeDaemonState(); got != DaemonProbeUncertain {
		t.Fatalf("garbage pid file: want uncertain, got %d", got)
	}

	// Too many fields: uncertain.
	writePIDFile(t, "123 456 789")
	if got := ProbeDaemonState(); got != DaemonProbeUncertain {
		t.Fatalf("overlong pid record: want uncertain, got %d", got)
	}

	// Provable corpse: far-out pid that maps to nothing.
	writePIDFile(t, "99999999")
	if got := ProbeDaemonState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("dead pid: want confirmed dead, got %d", got)
	}

	// New-format corpse with stale boot time.
	writePIDFile(t, "99999999 12345678")
	if got := ProbeDaemonState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("new-format corpse: want confirmed dead, got %d", got)
	}
}

// requireProcfs skips tests whose mechanism depends on a readable
// /proc: on platforms without it the product correctly falls back to
// signal-based liveness, where boot-time expectations do not apply.
func requireProcfs(t *testing.T) {
	t.Helper()
	if _, _, st := procBootTime(os.Getpid()); st != procOK {
		t.Skip("procfs unavailable on this platform")
	}
}

func TestProbeDaemonStateForeignAndOwnedProcesses(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("boot-time ownership is linux-only")
	}
	requireProcfs(t)

	dir := t.TempDir()
	setTestPIDPath(t, filepath.Join(dir, "minion.pid"))

	foreign := exec.Command("sleep", "60")
	if err := foreign.Start(); err != nil {
		t.Skipf("cannot start sleep: %v", err)
	}
	defer func() { _ = foreign.Process.Kill(); _, _ = foreign.Process.Wait() }()

	// New format with the CORRECT boot time: the recorded instance is alive.
	writePIDFile(t, strconv.Itoa(foreign.Process.Pid)+" "+bootTimeOf(t, foreign.Process.Pid))
	if got := ProbeDaemonState(); got != DaemonProbeAlive {
		t.Fatalf("recorded, alive instance: want alive, got %d", got)
	}

	// New format with a WRONG boot time: PID reused or forged.
	writePIDFile(t, strconv.Itoa(foreign.Process.Pid)+" 1")
	if got := ProbeDaemonState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("boot-time mismatch: want confirmed dead, got %d", got)
	}

	// Legacy format of a live process: record unfalsified, conservative.
	writePIDFile(t, strconv.Itoa(foreign.Process.Pid))
	if got := ProbeDaemonState(); got != DaemonProbeAlive {
		t.Fatalf("legacy live record: want alive, got %d", got)
	}
}

func TestProbeDaemonStateZombieIsDead(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("zombie detection is linux-only")
	}
	requireProcfs(t)

	dir := t.TempDir()
	setTestPIDPath(t, filepath.Join(dir, "minion.pid"))

	// Start a child, kill it, and deliberately never reap it: it stays a
	// zombie for as long as this test process exists.
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Skipf("cannot start sleep: %v", err)
	}
	pid := child.Process.Pid
	if err := child.Process.Kill(); err != nil {
		t.Skipf("cannot kill child: %v", err)
	}
	// Intentionally no Wait(): the child stays "Z" in /proc.
	time.Sleep(300 * time.Millisecond) // let the kill settle into 'Z'

	// New format, zombie: confirmed dead even though the PID still exists.
	writePIDFile(t, strconv.Itoa(pid)+" "+bootTimeOf(t, pid))
	if got := ProbeDaemonState(); got != DaemonProbeConfirmedDead {
		t.Fatalf("zombie: want confirmed dead, got %d", got)
	}
	// Reap to clean up after ourselves.
	_, _ = child.Process.Wait()
}

func TestUnsupportedPlatformNeverClassifiesDead(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only semantics")
	}
	setTestPIDPath(t, filepath.Join(t.TempDir(), "minion.pid"))
	writePIDFile(t, "123456 999")
	if got := ProbeDaemonState(); got != DaemonProbeUnsupported {
		t.Fatalf("windows: want unsupported, got %d", got)
	}
}

// ProcessServesThisHome must reject a live process belonging to a DIFFERENT
// state directory: a record copied between homes must never authorize
// signaling the other installation's scheduler (reviewer: copied-space /
// other-down / other-target).
func TestProcessServesThisHomeRejectsForeignHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no /proc on windows")
	}
	foreign := exec.Command("sleep", "30")
	foreign.Env = append(os.Environ(), "HOME="+t.TempDir())
	if err := foreign.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreign.Process.Kill(); _, _ = foreign.Process.Wait() }()
	if _, ours := classifyForHome(foreign.Process.Pid); ours {
		t.Fatal("process of a foreign HOME was classified as ours")
	}
	if ProcessServesThisHome(foreign.Process.Pid) {
		t.Fatal("foreign process was treated as serving this home")
	}

	same := exec.Command("sleep", "30")
	same.Env = os.Environ()
	if err := same.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = same.Process.Kill(); _, _ = same.Process.Wait() }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ours := classifyForHome(same.Process.Pid); ours {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("same-HOME process never classified as ours")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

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

// Ownership is decided by the FILES a process holds open, never by its
// HOME or its binary name. A foreign process is not ours; a same-HOME
// process that holds none of the state directory's files is not ours
// either; holding the state database makes a process a member (a client
// unless it also runs a serving subcommand); a log file inside the state
// tree confers nothing — which is exactly what keeps `rclone serve http`
// and `tail -f minion.log` from being mistaken for schedulers.
func TestProcessIdentityIsFileBased(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("descriptor identity is observable on linux only")
	}
	requireProcfs(t)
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
	SchedLockPath = filepath.Join(dir, "sched.lock")
	DBPath = filepath.Join(dir, "minion.db")
	if err := os.WriteFile(DBPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "minion.log")
	if err := os.WriteFile(logPath, nil, 0600); err != nil {
		t.Fatal(err)
	}

	start := func(path string, extraEnv []string) *exec.Cmd {
		t.Helper()
		cmd := exec.Command("sleep", "30")
		cmd.Env = append(os.Environ(), extraEnv...)
		if path != "" {
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			cmd.ExtraFiles = []*os.File{f}
			defer f.Close()
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
		return cmd
	}
	member := func(pid int) bool {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			role, ours := classifyForHome(pid)
			if ours {
				if role != RoleClient {
					t.Fatalf("a non-serving file holder must be a client, got role %v", role)
				}
				return true
			}
			if time.Now().After(deadline) {
				return false
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	foreign := start("", []string{"HOME=" + t.TempDir()})
	if _, ours := classifyForHome(foreign.Process.Pid); ours {
		t.Fatal("process of a foreign HOME was classified as ours")
	}
	if ProcessServesThisHome(foreign.Process.Pid) {
		t.Fatal("foreign process was treated as serving this state directory")
	}

	same := start("", nil)
	if member(same.Process.Pid) {
		t.Fatal("a same-HOME process holding none of the state directory's files was classified as ours")
	}

	holder := start(DBPath, nil)
	if !member(holder.Process.Pid) {
		t.Fatal("a process holding the state database was not classified as ours")
	}
	if ProcessServesThisHome(holder.Process.Pid) {
		t.Fatal("a database holder that runs no serving subcommand was treated as a scheduler")
	}

	logHolder := start(logPath, nil)
	if member(logHolder.Process.Pid) {
		t.Fatal("a log file inside the state tree must not confer ownership")
	}
}

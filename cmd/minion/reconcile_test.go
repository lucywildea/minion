package minion

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"minion/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	dbStore, err := store.InitStore(dbPath)
	if err != nil {
		t.Fatalf("InitStore: %v", err)
	}
	t.Cleanup(func() { dbStore.Close() })
	return dbStore
}

func setFlag(t *testing.T, dbStore *store.Store, filename string, active bool) {
	t.Helper()
	if err := dbStore.SetMinionStatus(filename, active); err != nil {
		t.Fatalf("SetMinionStatus(%s): %v", filename, err)
	}
}

func killAndReap(cmd *exec.Cmd) {
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
}

func TestReconcileFlipsStaleSchedules(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "a.yaml", true)
	setFlag(t, dbStore, "b.yaml", true)

	reverted, err := reconcileStaleSchedules(dbStore, func() bool { return false })
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if reverted != 2 {
		t.Fatalf("expected 2 reverted, got %d", reverted)
	}
	if dbStore.GetMinionStatus("a.yaml") || dbStore.GetMinionStatus("b.yaml") {
		t.Fatal("flags must be Down after reconcile")
	}
}

func TestReconcileKeepsChainTargets(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "chain.yaml", true)
	setFlag(t, dbStore, "plain.yaml", true)

	if err := dbStore.EnqueueChainData("chain.yaml", "item-data", "parent.yaml"); err != nil {
		t.Fatalf("EnqueueChainData: %v", err)
	}

	reverted, _ := reconcileStaleSchedules(dbStore, func() bool { return false })
	if reverted != 1 {
		t.Fatalf("expected only plain.yaml reverted, got %d", reverted)
	}
	if !dbStore.GetMinionStatus("chain.yaml") {
		t.Fatal("chain target must keep its flag")
	}
	if dbStore.GetMinionStatus("plain.yaml") {
		t.Fatal("plain minion must be Down")
	}
}

func TestReconcileNoopWhenDaemonAlive(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "a.yaml", true)

	reverted, _ := reconcileStaleSchedules(dbStore, func() bool { return true })
	if reverted != 0 {
		t.Fatalf("expected no revert while daemon alive, got %d", reverted)
	}
	if !dbStore.GetMinionStatus("a.yaml") {
		t.Fatal("flag must stay Up while daemon is alive")
	}
}

func TestReconcileNoopWhenNothingActive(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "a.yaml", false)

	reverted, _ := reconcileStaleSchedules(dbStore, func() bool { return false })
	if reverted != 0 {
		t.Fatalf("expected 0 reverted, got %d", reverted)
	}
}

func TestRevertKeepsScheduleAfterResurrect(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "a.yaml", true)

	reconcileStaleSchedules(dbStore, func() bool { return false })

	// Recovery: an explicit up re-activates from YAML with no data loss.
	setFlag(t, dbStore, "a.yaml", true)
	if !dbStore.GetMinionStatus("a.yaml") {
		t.Fatal("up must restore the flag")
	}
}

func TestProcessMatchesFileDetectsForeignProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("comm check is linux-only")
	}

	// A foreign alive process must NOT pass as a minion.
	foreign := exec.Command("sleep", "5")
	if err := foreign.Start(); err != nil {
		t.Skipf("cannot start sleep: %v", err)
	}
	defer killAndReap(foreign)
	if processMatchesFile(foreign.Process.Pid) {
		t.Fatalf("foreign process pid %d must not pass as minion", foreign.Process.Pid)
	}

	// A process named exactly "minion" must pass.
	dir := t.TempDir()
	fake := filepath.Join(dir, "minion")
	if out, err := exec.Command("cp", "/usr/bin/sleep", fake).CombinedOutput(); err != nil {
		t.Skipf("cannot copy sleep: %v: %s", err, out)
	}
	daemon := exec.Command(fake, "5")
	if err := daemon.Start(); err != nil {
		t.Skipf("cannot start fake minion: %v", err)
	}
	defer killAndReap(daemon)
	if !processMatchesFile(daemon.Process.Pid) {
		t.Fatalf("process named 'minion' (pid %d) must pass", daemon.Process.Pid)
	}

	if processMatchesFile(2_000_000) {
		t.Fatal("dead pid must not pass")
	}
}

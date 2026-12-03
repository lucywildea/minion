package minion

import (
	"path/filepath"
	"testing"

	"minion/internal/config"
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

func probeDead() config.DaemonProbe      { return config.DaemonProbeConfirmedDead }
func probeAlive() config.DaemonProbe     { return config.DaemonProbeAlive }
func probeUncertain() config.DaemonProbe { return config.DaemonProbeUncertain }

func TestReconcileFlipsStaleSchedules(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "a.yaml", true)
	setFlag(t, dbStore, "b.yaml", true)

	reverted, err := reconcileStaleSchedules(dbStore, probeDead)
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

func TestReconcileUncertaintyNeverFlips(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "a.yaml", true)

	// Unverifiable daemon state (missing/unreadable PID file, an
	// unclassifiable platform) must never clear a schedule.
	reverted, _ := reconcileStaleSchedules(dbStore, probeUncertain)
	if reverted != 0 {
		t.Fatalf("uncertain probe must not flip, got %d", reverted)
	}
	if !dbStore.GetMinionStatus("a.yaml") {
		t.Fatal("flag must stay Up on uncertainty")
	}
}

func TestReconcileFlipsChainTargetsLikeAnyOther(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "chain.yaml", true)
	setFlag(t, dbStore, "plain.yaml", true)

	if err := dbStore.EnqueueChainData("chain.yaml", "item-data", "parent.yaml"); err != nil {
		t.Fatalf("EnqueueChainData: %v", err)
	}

	// Chain inbox data is preserved by the store itself; the scheduler
	// flag follows the same truth rule as every other minion. A pending
	// chain item must not resurrect a schedule the dead daemon can no
	// longer run: recovery goes through an explicit `minion up`.
	reverted, _ := reconcileStaleSchedules(dbStore, probeDead)
	if reverted != 2 {
		t.Fatalf("expected both schedules flipped, got %d", reverted)
	}
	if dbStore.GetMinionStatus("chain.yaml") || dbStore.GetMinionStatus("plain.yaml") {
		t.Fatal("chain target must be Down like every other minion")
	}
}

func TestReconcileClearsStaleActiveJobs(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "a.yaml", true)
	if err := dbStore.MarkJobActive("a.yaml"); err != nil {
		t.Fatalf("MarkJobActive: %v", err)
	}

	reconcileStaleSchedules(dbStore, probeDead)

	jobs, err := dbStore.GetActiveJobs()
	if err != nil {
		t.Fatalf("GetActiveJobs: %v", err)
	}
	if jobs["a.yaml"] {
		t.Fatal("nothing can be Running while the scheduler is dead")
	}
}

func TestReconcileClearsActiveJobsOnlyOnConfirmedDeath(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "a.yaml", true)
	if err := dbStore.MarkJobActive("a.yaml"); err != nil {
		t.Fatalf("MarkJobActive: %v", err)
	}

	reconcileStaleSchedules(dbStore, probeAlive)
	if jobs, _ := dbStore.GetActiveJobs(); !jobs["a.yaml"] {
		t.Fatal("alive daemon: active job rows are real and must stay")
	}

	reconcileStaleSchedules(dbStore, probeUncertain)
	if jobs, _ := dbStore.GetActiveJobs(); !jobs["a.yaml"] {
		t.Fatal("uncertainty must not clear active job rows either")
	}
}

func TestReconcileNoopWhenDaemonAlive(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "a.yaml", true)

	reverted, _ := reconcileStaleSchedules(dbStore, probeAlive)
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

	reverted, _ := reconcileStaleSchedules(dbStore, probeDead)
	if reverted != 0 {
		t.Fatalf("expected 0 reverted, got %d", reverted)
	}
}

func TestRevertKeepsScheduleAfterResurrect(t *testing.T) {
	dbStore := newTestStore(t)
	setFlag(t, dbStore, "a.yaml", true)

	reconcileStaleSchedules(dbStore, probeDead)

	// Recovery: an explicit up re-activates from YAML with no data loss.
	setFlag(t, dbStore, "a.yaml", true)
	if !dbStore.GetMinionStatus("a.yaml") {
		t.Fatal("up must restore the flag")
	}
}

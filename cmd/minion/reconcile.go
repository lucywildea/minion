package minion

import (
	"fmt"
	"os"

	"minion/internal/config"
	"minion/internal/store"
)

// daemonSpawnedEnv marks a process that was started by runDetached. The
// detached daemon child must never reconcile, or its probe would read the
// stale PID file and clear the very flags that justify its own startup.
const daemonSpawnedEnv = "MINION_DAEMON_SPAWNED"

// daemonSpawnedByDetach reports whether this process is the detached daemon
// child spawned by runDetached.
func daemonSpawnedByDetach() bool {
	return os.Getenv(daemonSpawnedEnv) == "1"
}

// reconcileStaleSchedules enforces one rule on the DB:
//
//	is_active = 1  <=>  the scheduler daemon is running and will execute it
//
// When the master daemon dies without cleaning up (SIGKILL, reboot, crash),
// the PID file goes stale but minion_status still says "Up" for previously
// scheduled minions. Those rows are false: nothing will ever run them. They
// are flipped back to "Down" so that every reader of the DB observes the
// truth. Nothing is deleted: schedules live in the YAML files, and an
// explicit `minion up <name>` re-adds the schedule from there.
func reconcileStaleSchedules(dbStore *store.Store, daemonRunning func() bool) (int, error) {
	active, err := dbStore.GetActiveMinions()
	if err != nil || len(active) == 0 {
		return 0, nil
	}

	if daemonRunning() {
		return 0, nil
	}

	reverted := 0
	for name, isActive := range active {
		if !isActive {
			continue
		}
		// Minions with pending chain data keep their state; the chain
		// queue owns their lifecycle.
		if hasChain, err := dbStore.HasChainData(name); err == nil && hasChain {
			continue
		}
		if err := dbStore.SetMinionStatus(name, false); err == nil {
			reverted++
		}
	}

	return reverted, nil
}

// runReconcile opens the state DB and reconciles stale schedules. It is
// best-effort by design: every failure is swallowed so reconciliation can
// never break the actual command the user ran.
func runReconcile() {
	if daemonSpawnedByDetach() {
		return
	}
	dbStore, err := store.InitStore(config.DBPath)
	if err != nil {
		return
	}
	defer dbStore.Close()

	reverted, _ := reconcileStaleSchedules(dbStore, isDaemonRunning)
	if reverted > 0 {
		fmt.Printf("Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.\n", reverted)
	}
}

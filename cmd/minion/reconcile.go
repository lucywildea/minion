package minion

import (
	"fmt"
	"os"
	"runtime"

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
// It flips scheduled flags to Down only on confirmed daemon death (the PID
// file maps to a vanished process or to a program that is not a minion
// binary); anything unreadable or otherwise unverifiable is left alone.
// Orphaned active_jobs rows (a job killed mid-run) are cleared on the same
// evidence, since nothing can be Running while the scheduler is dead.
// Nothing is deleted: schedules live in the YAML files, and an explicit
// `minion up <name>` re-adds the schedule from there. Chain inbox data is
// never touched.
func reconcileStaleSchedules(dbStore *store.Store, probe func() config.DaemonProbe) (int, error) {
	// The probe can only classify on Linux: Windows returns EWINDOWed for
	// every Signal(0) and darwin lacks the /proc ownership evidence used to
	// confirm a foreign PID. Elsewhere: never clear anything.
	if runtime.GOOS != "linux" {
		return 0, nil
	}

	active, err := dbStore.GetActiveMinions()
	if err != nil || len(active) == 0 {
		return 0, nil
	}

	if probe() != config.DaemonProbeConfirmedDead {
		return 0, nil
	}

	// Nothing can be running while the scheduler is dead. A mid-run crash
	// leaves an active_jobs row that `list` would otherwise prefer for its
	// Running display forever.
	_ = dbStore.ClearActiveJobs()

	reverted := 0
	for name, isActive := range active {
		if !isActive {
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
// never break the actual command the user ran. The scheduler lock is held
// while probing and flipping so this can never race a concurrent `up` or
// TUI toggle that has just written a flag and is booting the daemon.
func runReconcile() {
	if daemonSpawnedByDetach() {
		return
	}
	unlock, err := config.LockScheduler()
	if err != nil {
		return
	}
	defer unlock()

	dbStore, err := store.InitStore(config.DBPath)
	if err != nil {
		return
	}
	defer dbStore.Close()

	reverted, _ := reconcileStaleSchedules(dbStore, config.ProbeDaemonState)
	if reverted > 0 {
		// Notice goes to stderr: inline runs stream canonical YAML results
		// on stdout, and this must never become a phantom document.
		fmt.Fprintln(os.Stderr,
			fmt.Sprintf("Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.", reverted))
	}
}

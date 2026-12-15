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

// transitionEnv marks a `run` process spawned by a flag-writing path (the
// TUI toggles) that has already reconciled and is about to legitimize a
// fresh flag; reconciling between the flag write and the daemon boot would
// undo it.
const transitionEnv = "MINION_TRANSITION"

// daemonSpawnedByDetach reports whether this process is the detached daemon
// child spawned by runDetached.
func daemonSpawnedByDetach() bool {
	return os.Getenv(daemonSpawnedEnv) == "1"
}

// daemonSpawnedThisProcess remembers the marker after the root hook
// consumes it: the env var is single-shot and unset before RunE, but the
// boot gate in runDaemon still needs to know this process IS that child.
var daemonSpawnedThisProcess bool

// transitionThisProcess is the same remembered grade for the TUI-spawned
// transition child: its parent already reconciled and still HOLDS the
// scheduler lock across this boot (that lock IS the coordination), so the
// child must not fence against its own parent and deadlock.
var transitionThisProcess bool

// spawnedByTransition reports whether this process was spawned by a
// flag-writing parent inside its own coordinated write+boot window.
func spawnedByTransition() bool {
	return os.Getenv(transitionEnv) == "1"
}

// reconcileStaleSchedules enforces one rule on the DB:
//
//	is_active = 1  <=>  the scheduler daemon is running and will execute it
//
// It clears orphaned active_jobs rows and flips scheduled flags to Down on
// confirmed daemon death only (the PID file maps to a vanished process, a
// zombie, or a process whose boot time mismatches the record); anything
// unreadable or otherwise unverifiable is left alone. Nothing is deleted:
// schedules live in the YAML files, and an explicit `minion up <name>`
// re-adds the schedule from there. Chain inbox data is never touched.
func reconcileStaleSchedules(dbStore *store.Store, probe func() config.DaemonProbe) (int, error) {
	if probe() != config.DaemonProbeConfirmedDead {
		return 0, nil
	}

	// Nothing can be running while the scheduler is dead. A mid-run crash
	// leaves an active_jobs row that `list` would otherwise prefer for its
	// Running display forever — including one-shot jobs with no schedule.
	// A cleanup that cannot be recorded must fail the repair: `list`
	// showing "Running" for a job that cannot exist is a lie.
	if err := dbStore.ClearActiveJobs(); err != nil {
		return 0, fmt.Errorf("could not clear orphaned job records: %w", err)
	}

	reverted := 0
	active, aerr := dbStore.GetActiveMinions()
	if aerr != nil {
		// Unknown schedule state is not "nothing to revert": callers use
		// this result to decide whether a boot is safe. Refuse.
		return reverted, fmt.Errorf("could not read schedule state: %w", aerr)
	}
	{
		for name, isActive := range active {
			if !isActive {
				continue
			}
			if err := dbStore.SetMinionStatus(name, false); err != nil {
				// A flag that cannot be reverted would be RESURRECTED by
				// any daemon booted from here. Refuse to pretend the
				// repair succeeded; callers must not boot.
				return reverted, err
			}
			reverted++
		}
	}

	return reverted, nil
}

// runReconcile opens the state DB and reconciles stale schedules. It is
// best-effort by design: reconciliation can never break the command the
// user ran. Locking rules:
//   - lock held by a legitimate writer (up / TUI toggle mid transition):
//     stand down silently — that writer is about to legitimize fresh flags;
//   - lock file unopenable: coordination is impossible; warn loudly on
//     stderr and DECLINE the repair — an unfenced flip can erase a
//     concurrent activation, and losing data is worse than delaying it;
//   - fresh install (no state DB yet): nothing to repair, skip quietly
//     without creating artifacts.
func runReconcile() {
	if _, err := os.Stat(config.DBPath); os.IsNotExist(err) {
		return // nothing scheduled yet: no DB, nothing to reconcile
	}

	unlock, acquired, err := config.TryLockScheduler()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Warning: scheduler lock unavailable; skipping repair this run (coordination is impossible).")
		return
	}
	if !acquired {
		return // another process is mid write+boot: do not interfere
	}
	defer unlock()

	dbStore, err := store.InitStore(config.DBPath)
	if err != nil {
		return
	}
	defer dbStore.Close()

	// VerifiedDeadState, not the raw probe: a live process holding the
	// lifetime lock makes the state Uncertain even when a tampered PID
	// file misclassifies, and Uncertain never authorizes repair.
	reverted, rerr := reconcileStaleSchedules(dbStore, config.VerifiedDeadState)
	if rerr != nil {
		fmt.Fprintf(os.Stderr, "Scheduler state repair failed: %v\n", rerr)
		os.Exit(1)
	}
	if reverted > 0 {
		// Notice goes to stderr: inline runs stream canonical YAML results
		// on stdout, and this must never become a phantom document.
		fmt.Fprintln(os.Stderr,
			fmt.Sprintf("Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.", reverted))
	}
}

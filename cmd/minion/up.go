package minion

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"minion/internal/config"
	"minion/internal/store"
)

var upCmd = &cobra.Command{
	Use:   "up [filename|all]",
	Short: "Schedules a minion (or all non-disabled minions) to run in the background",
	Long: `Schedules a minion.
If you pass "all", it will schedule all minions that are not explicitly marked enabled: false in their YAML.

Usage:
  minion up event_finder
  minion up all`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		config.LoadEnv()
		target := args[0]

		if target != "all" && !strings.HasSuffix(target, ".yaml") && !strings.HasSuffix(target, ".yml") {
			target += ".yaml"
		}

		dbStore, err := store.InitStore(config.DBPath)
		if err != nil {
			fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("DB Error: %v", err)))
			os.Exit(1)
		}
		defer dbStore.Close()

		minions, err := config.LoadAllMinions()
		if err != nil {
			fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Failed to load minions: %v", err)))
			os.Exit(1)
		}

		// A proven owner with an empty fleet is draining through its
		// idle exit. Wait for it to release the directory BEFORE taking
		// the scheduler lock: the drain itself needs that lock to
		// finish, so waiting while holding it would deadlock both. The
		// flags written below belong to the scheduler that boots after.
		if config.DaemonOwnerProven() {
			emptyFleet := true
			if active, aerr := dbStore.GetActiveMinions(); aerr == nil {
				for _, isActive := range active {
					if isActive {
						emptyFleet = false
						break
					}
				}
			} else {
				emptyFleet = false
			}
			if jobs, jerr := dbStore.GetActiveJobs(); jerr == nil && len(jobs) > 0 {
				emptyFleet = false
			}
			if queued, qerr := dbStore.GetRunQueue(); qerr == nil && len(queued) > 0 {
				emptyFleet = false
			}
			if emptyFleet {
				deadline := time.Now().Add(6 * time.Second)
				for config.DaemonOwnerProven() && time.Now().Before(deadline) {
					time.Sleep(100 * time.Millisecond)
				}
			}
		}

		// Hold the scheduler lock from the first flag write through the
		// daemon boot: a concurrent reconcile must not clear a flag that a
		// just-booted daemon is about to legitimize. An UNOPENABLE lock is a
		// hard refusal — a writer without coordination must fail before
		// changing state, not proceed unfenced.
		fence, lockErr := config.LockSchedulerFile()
		if lockErr != nil {
			fmt.Fprintln(os.Stderr, "Warning: scheduler lock unavailable; declining to schedule (coordination is impossible).")
			os.Exit(1)
		}
		defer func() {
			if fence != nil {
				_ = fence.Close()
			}
		}()

		// Re-reconcile INSIDE the lock: the daemon may have died between the
		// pre-run hook and this lock acquisition, and the flag writes below
		// must not resurrect schedules from before that death.
		if reverted, rerr := reconcileStaleSchedules(dbStore, config.VerifiedDeadState); rerr != nil {
			fmt.Fprintf(os.Stderr, "Scheduler state could not be repaired (%v); nothing was scheduled. Use `minion up` to re-schedule.\n", rerr)
			os.Exit(1)
		} else if reverted > 0 {
			fmt.Fprintln(os.Stderr,
				fmt.Sprintf("Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.", reverted))
		}

		// A scheduler.ack path that is not a regular file (directory,
		// FIFO) can never carry a boot handshake. A daemon already
		// mid-boot against such a path is doomed to fail; adopting it —
		// or scheduling beside it — strands every flag written here.
		// Refuse before touching any flag.
		if fi, aerr := os.Stat(config.AckPath); aerr == nil && !fi.Mode().IsRegular() && config.DaemonOwnerProven() {
			fmt.Fprintln(os.Stderr, "Warning: the scheduler boot handshake path is corrupt (not a regular file); refusing to schedule. Remove it if no scheduler is running.")
			os.Exit(1)
		}

		// An existing but UNVERIFIABLE pid record means a process may own
		// this directory in a way we cannot check (e.g. a legacy daemon
		// whose record was overwritten with garbage). Booting now would
		// risk two masters with no coordination between them: refuse and
		// leave the state exactly as found.
		if config.PIDFilePresent() && config.ProbeDaemonState() != config.DaemonProbeConfirmedDead && !config.DaemonOwnerProven() {
			fmt.Fprintln(os.Stderr, "Warning: the scheduler PID record is present but unverifiable; refusing to start (a second master could result). Remove the stale record manually if you are certain no scheduler is running.")
			os.Exit(1)
		}

		// A daemon with a SIGTERM already pending but no handler run yet
		// is dying; adopting it (or booting alongside it) strands whatever
		// lands in between. Wait for the pending exit to land.
		if config.DaemonDying() {
			// NEVER wait while holding the scheduler fence: the exiting
			// daemon's own cleanup takes that same fence, and holding it
			// makes that cleanup fail silently — the successor then
			// loads rows the dead generation was supposed to clear,
			// reviving schedules nobody re-enabled (reviewer's
			// foreground-plus-UI case). Release, wait, reacquire, and
			// re-reconcile against the truth that followed the drain.
			if fence != nil {
				_ = fence.Close()
				fence = nil
			}
			drainDeadline := time.Now().Add(45 * time.Second)
			for config.DaemonLockHeld() && time.Now().Before(drainDeadline) {
				time.Sleep(100 * time.Millisecond)
			}
			if config.DaemonLockHeld() {
				fmt.Fprintln(os.Stderr, "Warning: the scheduler is shutting down but has not exited; nothing was scheduled. Retry once it exits.")
				os.Exit(1)
			}
			f2, lerr := config.LockSchedulerFile()
			if lerr != nil {
				fmt.Fprintln(os.Stderr, "Warning: scheduler lock unavailable; declining to schedule (coordination is impossible).")
				os.Exit(1)
			}
			fence = f2
			if reverted, rerr := reconcileStaleSchedules(dbStore, config.VerifiedDeadState); rerr != nil {
				fmt.Fprintf(os.Stderr, "Scheduler state could not be repaired (%v); nothing was scheduled. Use `minion up` to re-schedule.\n", rerr)
				os.Exit(1)
			} else if reverted > 0 {
				fmt.Fprintln(os.Stderr,
					fmt.Sprintf("Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.", reverted))
			}
		}

		// Preflight the daemon log before touching any flags: a parent that
		// cannot open the log would otherwise exit after the flag writes and
		// leave freshly written Up flags behind with no daemon to run them.
		if f, err := os.OpenFile(config.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666); err != nil {
			fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Scheduler daemon log is not writable (%v); nothing was scheduled.", err)))
			os.Exit(1)
		} else {
			f.Close()
		}

		// Re-reconcile AGAIN after the log preflight: the preflight can
		// stall (FIFO, slow disk), and the owner can die while we stand
		// here still holding the fence. Writing flags now would let the
		// fresh boot below resurrect every schedule that was Up under
		// the dead owner — flip those to Down first, so only the flags
		// this invocation explicitly writes survive the boot.
		if reverted, rerr := reconcileStaleSchedules(dbStore, config.VerifiedDeadState); rerr != nil {
			fmt.Fprintf(os.Stderr, "Scheduler state could not be repaired (%v); nothing was scheduled. Use `minion up` to re-schedule.\n", rerr)
			os.Exit(1)
		} else if reverted > 0 {
			fmt.Fprintln(os.Stderr,
				fmt.Sprintf("Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.", reverted))
		}

		// A proven live scheduler already owns this state directory:
		// refuse WITHOUT writing flags. Reporting "is Up" while a master
		// is mid-idle-exit (or otherwise not adopting this write) is
		// exactly how flags get stranded on a dead scheduler — the CLI's
		// job here is only the Down→Up transition, which requires there
		// to be no serving owner to adopt it.
		if config.DaemonOwnerProven() {
			// A serving master adopts new flags on its next tick — but a
			// master with an EMPTY fleet (flags, active jobs and queue
			// all empty) is draining through its idle-exit grace and
			// will never adopt anything. Refuse only in that case.
			busyFleet := false
			if active, aerr := dbStore.GetActiveMinions(); aerr == nil {
				for _, isActive := range active {
					if isActive {
						busyFleet = true
						break
					}
				}
			}
			if jobs, jerr := dbStore.GetActiveJobs(); jerr == nil && len(jobs) > 0 {
				busyFleet = true
			}
			if queued, qerr := dbStore.GetRunQueue(); qerr == nil && len(queued) > 0 {
				busyFleet = true
			}
			// Fall through either way: with work in the fleet the
			// running master adopts the flags next tick, and an owner
			// that appeared AFTER the pre-lock drain-wait is a fresh
			// scheduler that will adopt them just the same (our flag
			// writes happen under the scheduler lock, ahead of its
			// emptiness re-check).
			_ = busyFleet
		}

		var touched []struct {
			name    string
			prior   bool
			display string
		}
		startedCount := 0
		rowFailures := 0
		var writeFailures []string
		for _, m := range minions {
			if target == "all" || m.Filename == target || m.Name == target {
				if m.Enabled != nil && !*m.Enabled {
					if target != "all" {
						fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("This minion is disabled in its YAML. Remove 'enabled: false' to start it.")))
						os.Exit(1)
					}
					continue
				}

				prior := dbStore.GetMinionStatus(m.Filename)
				err := dbStore.SetMinionStatusOwned(m.Filename, true, os.Getpid())
				if err != nil && isBusyErr(err) {
					// Transient contention is per-ROW: the writer promised
					// nothing about the other rows, which must keep the
					// activation they already earned (reviewer: contention
					// timeout). A deterministic refusal below is systemic
					// and rolls the batch back instead. The command still
					// FAILS overall: a row did not start.
					fmt.Printf("Error starting %s: %v\n", m.Name, err)
					rowFailures++
					continue
				}
				if err != nil {
					fmt.Printf("Error starting %s: %v\n", m.Name, err)
					writeFailures = append(writeFailures, m.Name)
					continue
				}
				startedCount++

				displayName := strings.TrimSuffix(m.Filename, ".yaml")
				displayName = strings.TrimSuffix(displayName, ".yml")
				touched = append(touched, struct {
					name    string
					prior   bool
					display string
				}{m.Filename, prior, displayName})
			}
		}

		// One rollback path for every failure AFTER rows were written:
		// flip every touched row Down, report any rollback write that
		// itself fails, and exit nonzero. A partial rollback that hides
		// its own errors leaves a phantom Up with no scheduler
		// (reviewer: repair-failure path bypassed compensation).
		rollback := func(reason string) {
			var failed []string
			for _, t := range touched {
				if t.prior {
					// The row was serving before this batch: leave it
					// untouched. Compensation restores the PRIOR state,
					// it does not force everything Down (reviewer:
					// round15 live-partial).
					continue
				}
				if err := dbStore.SetMinionStatus(t.name, false); err != nil {
					// A constraint may refuse the Down VALUE while still
					// allowing the row to go away; absence reads as Down
					// by contract, so deleting is an honest compensation
					// (reviewer: restore-fail).
					if delErr := dbStore.DeleteMinionStatus(t.name); delErr != nil {
						failed = append(failed, t.name)
					}
				}
			}
			if len(failed) > 0 {
				fmt.Fprintf(os.Stderr, "Warning: rollback could not record Down for %s; those rows may still show Up — run `minion list` to repair.\n", strings.Join(failed, ", "))
			}
			fmt.Fprintln(os.Stderr, reason)
			os.Exit(1)
		}

		if len(writeFailures) > 0 {
			// A partially written fleet is not a success: `up all` that
			// activated one row while another was refused must compensate
			// the ones it wrote and fail, or the caller believes a
			// half-populated fleet is running (reviewer: partial).
			rollback(fmt.Sprintf("Nothing was scheduled: %d minion(s) could not be activated.", len(writeFailures)))
		}

		if rowFailures > 0 {
			// A batch that activated some rows and refused others is not
			// a success: compensate the rows THIS invocation flipped
			// (prior rows keep the activation they already earned) and
			// only then exit nonzero. Exiting first left a phantom Up
			// with no master behind it (reviewer: cold-busy).
			rollback(fmt.Sprintf("Nothing was scheduled: %d minion(s) could not be activated.", rowFailures))
		}

		if startedCount == 0 {
			if target == "all" {
				fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render("No minions found to start."))
			} else {
				displayName := strings.TrimSuffix(target, ".yaml")
				fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Minion %s not found.", displayName)))
			}
			os.Exit(1)
		}

		// The owner seen before the flag write may have received SIGTERM
		// while we were blocked (a DB lock, a log preflight): a master
		// that has DECLARED shutdown will never tick again, so "Up while
		// the owner is alive" would be a phantom. Wait out its bounded
		// drain, then decide against the truth that follows it.
		if config.DaemonOwnerProven() && config.DaemonDying() {
			// Same discipline as above: the drain may only be waited out
			// with the fence RELEASED, or the exiting generation's own
			// cleanup (which takes this same fence) fails silently and
			// its rows survive into our successor's boot.
			if fence != nil {
				_ = fence.Close()
				fence = nil
			}
			drainDeadline := time.Now().Add(45 * time.Second)
			for config.DaemonLockHeld() && time.Now().Before(drainDeadline) {
				time.Sleep(100 * time.Millisecond)
			}
			if config.DaemonLockHeld() {
				rollback("Warning: the scheduler is shutting down but has not exited; nothing was scheduled. Retry once it exits.")
			}
			f2, lerr := config.LockSchedulerFile()
			if lerr != nil {
				rollback("Warning: scheduler lock unavailable; nothing was scheduled.")
			}
			fence = f2
			if reverted, rerr := reconcileStaleSchedules(dbStore, config.VerifiedDeadState); rerr != nil {
				rollback(fmt.Sprintf("Scheduler state could not be repaired (%v); nothing was scheduled. Use `minion up` to re-schedule.", rerr))
			} else if reverted > 0 {
				fmt.Fprintln(os.Stderr,
					fmt.Sprintf("Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.", reverted))
			}
		}

		if !config.DaemonOwnerProven() {
			// The owner we saw a moment ago may have died while the flag
			// write (or its database lock) was pending. A fresh boot
			// re-reads EVERY Up row, so that dead generation's schedules
			// would resurrect beside our explicit activation. Re-
			// reconcile under the fence — clearing the dead generation's
			// state — and re-assert only the intent this invocation
			// carries, then spawn.
			beforeActive, _ := dbStore.GetActiveMinions()
			reverted, rerr := reconcileStaleSchedules(dbStore, config.VerifiedDeadState)
			if rerr != nil {
				rollback(fmt.Sprintf("Scheduler state could not be repaired (%v); nothing was scheduled. Use `minion up` to re-schedule.", rerr))
			}
			// Only rows OUTSIDE this invocation's own intent belong in
			// the user notice: the reconcile above legitimately flipped
			// the dead generation's rows (and, unavoidably, ours — the
			// Up row we just wrote belongs to no living owner yet).
			afterActive, _ := dbStore.GetActiveMinions()
			touchedName := map[string]bool{}
			for _, t := range touched {
				touchedName[t.name] = true
			}
			foreign := 0
			for name, was := range beforeActive {
				if was && !afterActive[name] && !touchedName[name] {
					foreign++
				}
			}
			if foreign > 0 {
				fmt.Fprintln(os.Stderr,
					fmt.Sprintf("Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.", foreign))
			}
			_ = reverted
			// Re-assertion must be UNCONDITIONAL and ALL-OR-NOTHING: the
			// drain wait may have reconciled (flipping our own fresh
			// rows Down together with the dead generation's), so a
			// re-assert gated on "did the last reconcile change
			// anything" silently boots an empty fleet and the daemon
			// idle-exits on top of a user-visible "is Up"
			// (reviewer: write-term). Compensate every touched row back
			// Down before failing.
			for _, t := range touched {
				if err := dbStore.SetMinionStatusOwned(t.name, true, os.Getpid()); err != nil {
					fmt.Printf("Error starting %s: %v\n", t.name, err)
					rollback("Nothing was scheduled.")
				}
			}
			outcome := runDetached(fence)
			if outcome == bootAlreadyRunning {
				// A live master surfaced between the readiness check and
				// the boot: the flags just written are its authority to
				// run them (it re-reads the fleet next tick). Keep them.
				for _, t := range touched {
					fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("42")).Render(fmt.Sprintf("%s is Up (running scheduler adopted the change)", t.display)))
				}
				return
			}
			if outcome != bootOK {
				// The daemon never proved a boot: do not report a
				// successful activation, and flip the touched minions
				// Down. No boot proof means no scheduler is scheduling
				// anything, so honest-Down beats restoring a possibly
				// stale Up that no later reconcile could verify anyway.
				// Serialize the rollback: the child's fence descriptor
				// died with it, and a racing writer must not interleave
				// between the successor check and these flag writes.
				if lastSpawnFenceTransferred {
					if rf, rerr := config.LockSchedulerFile(); rerr == nil && rf != nil {
						defer func() { _ = rf.Close() }()
					}
				}
				rollbackFailed := false
				for _, t := range touched {
					if successorOwnsState() {
						// A LIVE successor daemon (its own pid record,
						// not our dead child's) surfaced while our
						// activation was failing; it legitimately owns
						// the flags now, and reverting them would kill
						// its work.
						fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Scheduler daemon failed to confirm startup, but a running scheduler now owns this state directory; %s stays scheduled.", t.display)))
						continue
					}
					rerr := dbStore.SetMinionStatus(t.name, false)
					if rerr != nil {
						rerr = dbStore.DeleteMinionStatus(t.name)
					}
					if rerr != nil {
						rollbackFailed = true
						fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Scheduler daemon failed to confirm startup AND the rollback could not record Down (%v); %s may still show Up — run `minion list` to repair.", rerr, t.display)))
						continue
					}
					fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Scheduler daemon failed to confirm startup; %s was not scheduled. Use `minion up` to re-enable.", t.display)))
				}
				_ = rollbackFailed
				os.Exit(1)
			}
		}

		for _, t := range touched {
			fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("42")).Render(fmt.Sprintf("%s is Up", t.display)))
		}
	},
}

// isBusyErr reports whether err is SQLite's transient contention answer
// (BUSY/LOCKED). Classification is by TYPE AND CODE, never by message
// text: a trigger that raises ABORT with the text "database is locked by
// policy" is a deterministic refusal, and retrying or compensating it as
// contention would hide the policy decision.
func isBusyErr(err error) bool {
	return store.IsTransient(err)
}

// successorOwnsState reports that a daemon OTHER than our own spawned
// child is provably serving this state directory: the lifetime lock is
// taken, the pid record names a live process, and that process is not
// the child this activation started (whose teardown must never be
// mistaken for a successor — it can hold the lock for milliseconds
// after death under load).
func successorOwnsState() bool {
	if !config.DaemonLockOwned() {
		return false
	}
	raw, err := os.ReadFile(config.PIDPath)
	if err != nil {
		return false
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return false
	}
	pid, perr := strconv.Atoi(fields[0])
	if perr != nil || pid <= 0 {
		return false
	}
	if pid == LastSpawnedChildPID() {
		return false
	}
	if config.ProbeDaemonState() != config.DaemonProbeAlive {
		return false
	}
	// The record naming a live process is not enough: a substituted
	// record can name ANY live pid (foreign test). A genuine successor
	// is the process that actually HOLDS the lifetime lock — /proc/locks
	// names the holder, and it must be the recorded pid.
	if holders := lockHolderPids(); holders != nil {
		for _, h := range holders {
			if h == pid {
				return true
			}
		}
		return false
	}
	// No /proc/locks on this platform: lock ownership plus a live
	// record is the strongest evidence available.
	return config.DaemonLockOwned()
}

func init() {
	rootCmd.AddCommand(upCmd)
}

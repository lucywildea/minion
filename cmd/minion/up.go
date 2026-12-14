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

		// Preflight the daemon log before touching any flags: a parent that
		// cannot open the log would otherwise exit after the flag writes and
		// leave freshly written Up flags behind with no daemon to run them.
		if f, err := os.OpenFile(config.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666); err != nil {
			fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Scheduler daemon log is not writable (%v); nothing was scheduled.", err)))
			os.Exit(1)
		} else {
			f.Close()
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
				if err := dbStore.SetMinionStatus(m.Filename, true); err != nil {
					fmt.Printf("Error starting %s: %v\n", m.Name, err)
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

		if startedCount == 0 {
			if target == "all" {
				fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render("No minions found to start."))
			} else {
				displayName := strings.TrimSuffix(target, ".yaml")
				fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Minion %s not found.", displayName)))
			}
			os.Exit(1)
		}

		if !config.DaemonOwnerProven() {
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
				if rf, rerr := config.LockSchedulerFile(); rerr == nil && rf != nil {
					defer func() { _ = rf.Close() }()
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
					if rerr := dbStore.SetMinionStatus(t.name, false); rerr != nil {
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

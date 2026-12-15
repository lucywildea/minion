package minion

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"minion/internal/config"
	"minion/internal/store"
)

var pidTarget string

var downCmd = &cobra.Command{
	Use:   "down [filename|all]",
	Short: "Unschedules a minion, or stops the entire background daemon",
	Long: `If no arguments are provided, it completely shuts down the master background daemon and all running tasks.
If a filename (or "all") is provided, it marks the minion as Inactive (unscheduled). 

If you unschedule the last active minion, it will automatically shut down the master daemon to save resources.

Usage:
  minion down                 (Kills master daemon completely)
  minion down event_finder    (Unschedules event_finder)
  minion down all             (Unschedules all minions)`,
	Args: cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		config.LoadEnv()

		// --pid-target is the TUI-retirement contract: signal EXACTLY
		// the recorded daemon or nothing at all. Dispatch on the flag
		// being PRESENT, not on its value — an empty or unparsable
		// record must never fall through to the unrestricted kill path.
		if cmd.Flags().Changed("pid-target") {
			killDaemonTarget(pidTarget)
			return
		}

		if len(args) == 0 {
			killDaemon()
			return
		}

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

		stoppedCount := 0
		for _, m := range minions {
			if target == "all" || m.Filename == target || m.Name == target {
				if err := dbStore.SetMinionStatus(m.Filename, false); err != nil {
					fmt.Printf("Error stopping %s: %v\n", m.Name, err)
					continue
				}
				stoppedCount++

				displayName := strings.TrimSuffix(m.Filename, ".yaml")
				displayName = strings.TrimSuffix(displayName, ".yml")
				fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render(fmt.Sprintf("%s is Down", displayName)))
			}
		}

		if stoppedCount == 0 {
			if target != "all" {
				displayName := strings.TrimSuffix(target, ".yaml")
				fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Minion %s not found.", displayName)))
			}
			os.Exit(1)
		}

		// Clear stale entries so daemon can self-exit cleanly
		if target == "all" {
			_ = dbStore.ClearActiveJobs()
			_ = dbStore.ClearAbortQueue()
		}
	},
}

func init() {
	downCmd.Flags().StringVar(&pidTarget, "pid-target", "", "")
	_ = downCmd.Flags().MarkHidden("pid-target")
	rootCmd.AddCommand(downCmd)
}

// killDaemonTarget stops the daemon named by a pid record captured by a
// caller BEFORE this helper was spawned (the TUI retirement). Ownership
// is verified against the record's boot time and the signal is refused
// quietly when the pid now belongs to a different process: a successor
// daemon booted while retirement was in flight is never killed.
func killDaemonTarget(record string) {
	fields := strings.Fields(record)
	if len(fields) == 0 {
		return
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return
	}
	// A record without its boot-time identity cannot be verified; a
	// missing or partial target is a REFUSAL, never a wildcard kill.
	if runtime.GOOS != "windows" {
		if len(fields) < 2 || !config.VerifyRecordOwnership(pid, fields[1]) {
			return
		}
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	// The FINAL decision is serialized with activation: take the
	// scheduler lock, re-read DB truth, then signal — all in one critical
	// section. A writer that lands after this decision released the lock
	// sees no serving owner (or a live one) truthfully; a writer that
	// landed before it is visible here and vetoes the retirement.
	// Waiting for the daemon to EXIT happens after the lock is released:
	// the daemon's own shutdown takes locks, and waiting under them is a
	// guaranteed cycle.
	unlock, acquired, lerr := config.TryLockScheduler()
	if lerr != nil || !acquired {
		// Coordination impossible, or an activation is in flight right
		// now: either way this retirement stands down. Its flag flip is
		// already done; the daemon's own idle check retires it later.
		return
	}
	// Work or schedules that arrived AFTER this retirement was decided
	// keep the daemon alive: a queued run, an active job, or any active
	// schedule means stopping now would strand real work (the schedule
	// may have been re-enabled by another client moments ago). READ
	// FAILURES also veto — a helper that cannot see the truth must not
	// act on a guess.
	if dbStore, derr := store.InitStore(config.DBPath); derr != nil {
		unlock()
		return
	} else {
		pending := false
		if active, aerr := dbStore.GetActiveMinions(); aerr != nil {
			pending = true
		} else {
			for _, isActive := range active {
				if isActive {
					pending = true
					break
				}
			}
		}
		if q, qerr := dbStore.GetRunQueue(); qerr != nil || len(q) > 0 {
			pending = true
		}
		if jobs, jerr := dbStore.GetActiveJobs(); jerr != nil || len(jobs) > 0 {
			pending = true
		}
		dbStore.Close()
		if pending {
			unlock()
			return
		}
	}
	// Ownership was verified at decision time (record + boot time); this
	// second check closes the window between that verification and now.
	if runtime.GOOS != "windows" && !config.VerifyRecordOwnership(pid, fields[1]) {
		unlock()
		return
	}
	// A record naming a LIVE process of another state directory is a
	// copied/stale artifact: never signal it (reviewer: other-target).
	if runtime.GOOS != "windows" && config.ProbeProcessPID(pid) != config.DaemonProbeConfirmedDead && config.ProcessProvablyForeign(pid) {
		unlock()
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("The recorded scheduler belongs to a different state directory; refusing to stop it."))
		return
	}

	// A live PID reused by an unrelated process is not ours to signal:
	// keep the record as evidence and say so, instead of killing a
	// stranger (reviewer: round16 stale-client).
	if runtime.GOOS != "windows" && config.ProbeProcessPID(pid) != config.DaemonProbeConfirmedDead && config.ProcessKnownNonMinion(pid) {
		unlock()
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("The recorded PID is alive but is not a Minion scheduler; refusing to signal it. Remove the record manually if you are certain."))
		return
	}

	if runtime.GOOS != "windows" {
		if err := process.Signal(syscall.Signal(0)); err != nil {
			unlock()
			return // already gone, or never ours
		}
		err = process.Signal(syscall.SIGTERM)
	} else {
		exec.Command("taskkill", "/PID", fields[0]).Run()
	}
	unlock()
	if err != nil && !strings.Contains(err.Error(), "process already finished") {
		return
	}
	// Bounded and incarnation-aware: signal 0 answers "alive" for an
	// unreaped zombie, which used to block this wait (and TUI input)
	// forever. ProbeProcessPID sees zombies as dead; the deadline keeps a
	// wedged process from blocking the caller indefinitely either way.
	waitDeadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(waitDeadline) {
		if config.ProbeProcessPID(process.Pid) == config.DaemonProbeConfirmedDead {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func killDaemon() {
	pidBytes, err := os.ReadFile(config.PIDPath)
	if err != nil {
		return
	}

	pidStr := strings.TrimSpace(string(pidBytes))
	// PID files carry "pid" or "pid bootTime"; the boot time is the
	// ownership proof that keeps a recycled PID from being signaled.
	fields := strings.Fields(pidStr)
	if len(fields) == 0 {
		return
	}
	pidStr = fields[0]
	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		_ = os.Remove(config.PIDPath)
		return
	}

	// Ownership check BEFORE any signal: a reused PID must never be
	// stopped by a stale record. Legacy pid-only records (and platforms
	// without a probe) fall back to plain liveness, exactly as upstream.
	if runtime.GOOS != "windows" && len(fields) > 1 && !config.VerifyRecordOwnership(pid, fields[1]) {
		// Record no longer matches a live child process: refuse quietly.
		_ = os.Remove(config.PIDPath)
		return
	}
	// Same PID, same boot time, WRONG state directory: a record copied
	// from another installation must never let `down` kill that
	// installation's scheduler (reviewer: other-down). Zombies are
	// exempt: they serve nothing and this path must still reap them.
	if runtime.GOOS != "windows" && config.ProbeProcessPID(pid) != config.DaemonProbeConfirmedDead && config.ProcessProvablyForeign(pid) {
		_ = os.Remove(config.PIDPath)
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("The recorded scheduler belongs to a different state directory; refusing to stop it."))
		return
	}

	// A live PID reused by an unrelated process is not ours to signal:
	// keep the record as evidence and say so, instead of killing a
	// stranger (reviewer: round16 stale-client).
	if runtime.GOOS != "windows" && config.ProbeProcessPID(pid) != config.DaemonProbeConfirmedDead && config.ProcessKnownNonMinion(pid) {
		_ = os.Remove(config.PIDPath)
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("The recorded PID is alive but is not a Minion scheduler; refusing to signal it. Remove the record manually if you are certain."))
		return
	}

	process, err := os.FindProcess(pid)
	if err != nil {
		_ = os.Remove(config.PIDPath)
		return
	}

	// Check if it's already dead. Windows cannot use the signal probe at
	// all (Signal(0) is unsupported there and errors for any pid) — it
	// must fall through to the taskkill path instead of classifying the
	// process as dead and discarding the PID file.
	if runtime.GOOS != "windows" {
		if err := process.Signal(syscall.Signal(0)); err != nil {
			_ = os.Remove(config.PIDPath)
			return
		}
	}

	if runtime.GOOS == "windows" {
		exec.Command("taskkill", "/PID", pidStr).Run()
	} else {
		err = process.Signal(syscall.SIGTERM)
	}

	if err != nil && !strings.Contains(err.Error(), "process already finished") {
		return
	}

	// Wait for process to actually exit — bounded and zombie-aware, the
	// same discipline killDaemonTarget uses: signal 0 answers success for
	// an unreaped zombie, which blocked `down` indefinitely (reviewer's
	// down_wait case: 32 s stuck at state Z).
	waitDeadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(waitDeadline) {
		if config.ProbeProcessPID(process.Pid) == config.DaemonProbeConfirmedDead {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
}

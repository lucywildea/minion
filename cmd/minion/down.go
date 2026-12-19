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
	// Positive file evidence decides who may be signalled. A record that
	// names a live process holding none of this state directory's
	// scheduler resources — a copied record, a client, a recycled PID —
	// is refused: no signal is sent and the record stays as evidence.
	switch auth, why := config.SignalAuthorityFor(pid); auth {
	case config.SignalRefused:
		unlock()
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render(fmt.Sprintf("The recorded PID is alive but %s; refusing to signal it. The record was kept.", why)))
		return
	case config.SignalUnverified:
		// Same rule as bare `down`: on a platform that cannot show which
		// process owns the lock, ask the owner instead of signalling a pid
		// taken from a record.
		if !stopByRequest(pid) {
			unlock()
			fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("The platform cannot verify this process; a stop request was left and nothing was signalled. The record was kept."))
			return
		}
		_ = os.Remove(config.PIDPath)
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

// stopByRequest asks the scheduler of THIS record's generation to shut
// itself down, then confirms that it actually went.
//
// This is the ONLY way an unverified `down` may act. Lock contention proves
// that somebody holds the lock, not that the pid in a record holds it: a
// stale record plus an unrelated process that happens to hold the lock
// (shared or exclusive) would otherwise authorize killing an innocent pid
// (reviewer: the fallback returned 0 and terminated a disposable child).
// The ask names the generation it is addressed to, so a stale request can
// never stop a successor, and success requires observing the shutdown.
func stopByRequest(pid int) bool {
	if !config.DaemonLockOwned() {
		return false
	}
	// Address the request to the generation the ack describes, when there
	// is one; a request that names the wrong pid or token is ignored by
	// whoever consumes it.
	token := ""
	if ackPid, ackToken, ok := config.DaemonAckGeneration(); ok && ackPid == pid {
		token = ackToken
	}
	if err := config.RequestStop(pid, token); err != nil {
		return false
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		if !processAlive(pid) {
			return true
		}
	}
	return false
}

// processAlive reports whether pid currently exists, without sending it a
// signal that could act on the process.
func processAlive(pid int) bool {
	probe, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return probe.Signal(syscall.Signal(0)) == nil
}

func killDaemon() {
	pidBytes, err := os.ReadFile(config.PIDPath)
	if err != nil {
		return
	}

	fields := strings.Fields(string(pidBytes))
	if len(fields) == 0 {
		return
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		// Nothing named by the record can be verified, so nothing is
		// signalled. The record stays as evidence instead of being
		// deleted on a guess.
		fmt.Fprintln(os.Stderr, "The scheduler PID record is unreadable; refusing to signal anything. Remove it manually if you are certain no scheduler is running.")
		os.Exit(1)
	}

	// A process that is provably gone (or a zombie) is not signalled: the
	// record is what is dead, and the kernel has already released its
	// locks. Linux is the only platform whose probe sees zombies.
	if runtime.GOOS == "linux" && config.ProbeProcessPID(pid) == config.DaemonProbeConfirmedDead {
		_ = os.Remove(config.PIDPath)
		return
	}

	// A record that carries a boot time must match the live process in
	// EVERY branch, whether or not the process looks like a scheduler. A
	// generation mismatch is never overridden by other evidence.
	if len(fields) > 1 && !config.VerifyRecordOwnership(pid, fields[1]) {
		fmt.Fprintf(os.Stderr, "Refusing to signal PID %d: the recorded boot time does not match the live process. The PID record was kept.\n", pid)
		os.Exit(1)
	}

	// Authority to signal comes from positive evidence: only a process
	// that provably serves this state directory may be signalled.
	// Where descriptor ownership is not observable (no procfs), the record
	// is the only evidence available — a two-field record has already been
	// verified above, and a pid-only record is accepted only when the
	// lifetime lock is held AND this installation's own boot handshake
	// names the same pid. An arbitrary pid-only record is refused.
	switch auth, why := config.SignalAuthorityFor(pid); auth {
	case config.SignalRefused:
		fmt.Fprintf(os.Stderr, "Refusing to signal PID %d: %s. The PID record was kept; remove it manually if you are certain no scheduler is running.\n", pid, why)
		os.Exit(1)
	case config.SignalUnverified:
		if len(fields) < 2 {
			if stopByRequest(pid) {
				_ = os.Remove(config.PIDPath)
				fmt.Println("The scheduler acknowledged the stop request and exited.")
				return
			}
			fmt.Fprintf(os.Stderr, "Refusing to signal PID %d: this platform cannot prove which process owns the scheduler lock, so the record alone is not authority. A stop request was left; the PID record was kept.\n", pid)
			os.Exit(1)
		}
	}

	process, err := os.FindProcess(pid)
	if err != nil {
		// The process cannot be addressed at all: nothing to signal, and
		// nothing was verified, so the record stays.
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
		exec.Command("taskkill", "/PID", fields[0]).Run()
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

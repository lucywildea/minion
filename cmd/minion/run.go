package minion

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
	"github.com/robfig/cron/v3"
	"github.com/spf13/cobra"

	"minion/internal/character"
	"minion/internal/config"
	"minion/internal/delivery"
	"minion/internal/engine"
	"minion/internal/store"
	"minion/internal/types"
)

var detached bool

var runCmd = &cobra.Command{
	Use:   "run [filename | key=value ...]",
	Short: "Run an inline or saved minion, or start the master daemon",
	Long: `If no filename is provided, starts the master daemon in the background or foreground.

If a filename is provided, it queues the saved minion for execution by the master daemon.
If key=value assignments are provided, it runs an ephemeral minion synchronously.`,
	Args:         validateRunArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if isInlineRun(args) {
			if detached {
				return fmt.Errorf("--detach cannot be used with an inline run")
			}
			return runInline(cmd, args)
		}

		config.LoadEnv()

		if len(args) == 1 {
			queueMinionRun(args[0])
			return nil
		}

		// A dying owner (SIGTERM pending or shutdown declared) still
		// answers the PID gate as "running" for its last moments; waiting
		// here — before the gate — keeps it from being reported to a
		// toggle as an adoption. The lifetime lock is released exactly
		// at process exit.
		if config.DaemonDying() {
			deadline := time.Now().Add(5 * time.Second)
			for config.DaemonLockHeld() && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
			}
		}

		checkPIDLock()

		if detached {
			// A transition child (TUI toggle) was spawned by a parent
			// that already reconciled and still HOLDS the scheduler
			// lock: that lock is the coordination, and fencing here
			// would deadlock against the parent waiting on our exit.
			var unfence *os.File
			if !transitionThisProcess {
				// Fence the boot under the scheduler lock and reconcile
				// inside it: a master that died since the pre-run hook
				// must not have its stale flags resurrected by the
				// daemon we are about to start. The fence is handed to
				// the child at spawn and released at its readiness.
				fence, ok, lockErr := acquireSchedulerFenceBounded(5 * time.Second)
				if lockErr != nil || !ok {
					fmt.Fprintln(os.Stderr, "Warning: scheduler lock unavailable; declining to start (coordination is impossible).")
					os.Exit(1)
				}
				unfence = fence
				defer func() {
					if unfence != nil {
						_ = unfence.Close()
					}
				}()
				if reStore, rerr := store.InitStore(config.DBPath); rerr == nil {
					if reverted, rerr := reconcileStaleSchedules(reStore, config.VerifiedDeadState); rerr != nil {
						reStore.Close()
						fmt.Fprintf(os.Stderr, "Scheduler state could not be repaired (%v); refusing to start. Use `minion up` to re-schedule.\n", rerr)
						os.Exit(1)
					} else if reverted > 0 {
						fmt.Fprintf(os.Stderr, "Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.\n", reverted)
					}
					reStore.Close()
				}
			}
			if !config.DaemonOwnerProven() {
				switch runDetached(unfence) {
				case bootOK:
					// daemon confirmed
				case bootAlreadyRunning:
					fmt.Println("Another scheduler is already running for this state directory.")
				default:
					fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("Scheduler daemon failed to confirm startup."))
					os.Exit(1)
				}
			}
			return nil
		}

		runDaemon()
		return nil
	},
}

func init() {
	runCmd.Flags().BoolVarP(&detached, "detach", "d", false, "Run daemon in the background")
	rootCmd.AddCommand(runCmd)
}

func validateRunArgs(_ *cobra.Command, args []string) error {
	if len(args) <= 1 || isInlineRun(args) {
		return nil
	}
	return fmt.Errorf("accepts one filename or one or more key=value assignments")
}

func isInlineRun(args []string) bool {
	return len(args) > 0 && strings.Contains(args[0], "=")
}

func runInline(cmd *cobra.Command, assignments []string) error {
	m, err := config.ParseInline(assignments)
	if err != nil {
		return err
	}
	config.LoadExistingEnv()
	return runInlineConfig(cmd, m)
}

func runInlineConfig(cmd *cobra.Command, m *config.MinionConfig) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()

	var results []types.Item
	runCtx := &engine.RunContext{
		Ephemeral: true,
		OnResult: func(item types.Item) {
			results = append(results, item)
		},
		OnStep: func(step, details string, isError bool) {
			if isError {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", step, details)
			}
		},
	}

	runErr := engine.RunMission(ctx, m, runCtx)
	if err := writeInlineResults(cmd.OutOrStdout(), results); err != nil {
		return fmt.Errorf("write results: %w", err)
	}
	if runErr != nil {
		return fmt.Errorf("inline run failed: %w", runErr)
	}
	if runCtx.Stats != nil && runCtx.Stats.Errors > 0 {
		return fmt.Errorf("inline run completed with %d error(s)", runCtx.Stats.Errors)
	}
	return nil
}

func writeInlineResults(w io.Writer, items []types.Item) error {
	for i := range items {
		data, err := delivery.MarshalFileRecordYAML(&items[i])
		if err != nil {
			return err
		}

		if i > 0 {
			if _, err := io.WriteString(w, "---\n"); err != nil {
				return err
			}
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
	}
	return nil
}

// newBootToken generates the per-launch incarnation token embedded in the
// ack record, binding a readiness ack to the exact launch that spawned the
// child (retained records and recycled PIDs cannot satisfy a later launch).
func newBootToken() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		// No stronger value available; uniqueness across concurrent
		// launches is what matters, and the pid prefix already scopes it.
		return fmt.Sprintf("%d%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func checkPIDLock() {
	// Refuse only with EVIDENCE of a serving owner: the lifetime lock is
	// held by a live process, or the probe classifies the recorded
	// process as Alive. Unverifiable records (unreadable, stale,
	// probe-Unsupported) must NOT block an explicit start — the child's
	// lifetime lock arbitrates where coordination exists, and refusing on
	// a stale record would leave every lost state file unrecoverable.
	// Exit 3 = adoption semantics for a `run -d` parent.
	if !config.DaemonOwnerProven() && config.ServingSchedulerForHome() {
		// A live serving scheduler exists even though the record/lock
		// cannot prove it (a legacy release keeps no lifetime lock and
		// its pid file may be gone). Booting here would run a second
		// master beside it and double-schedule every row (reviewer:
		// legacy-done). Exit 3 = contention: launchers adopt the
		// existing master and leave their flag for its next tick.
		fmt.Println("Another scheduler is already serving this state directory; the running master will adopt the change. Not starting a second one.")
		os.Exit(3)
	}
	if config.DaemonOwnerProven() {
		if config.DaemonDying() {
			// The "owner" has declared shutdown: it will never tick
			// again, so adopting it strands everything queued or
			// written for it. Refuse; the caller waits or retries.
			fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("The scheduler is shutting down; refusing to adopt it (nothing was started)."))
			os.Exit(4)
		}
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("42")).Render("Another scheduler is already running for this state directory."))
		os.Exit(3)
	}
	// A record that exists but is NOT provably dead means a serving
	// process may own this directory in a way we cannot check (garbage
	// record, or a live legacy daemon that holds no lifetime lock, or —
	// on signal-only platforms — an unreaped zombie its probe calls
	// alive). Booting now risks a second master with no coordination:
	// refuse honestly instead.
	if config.PIDFilePresent() && config.ProbeDaemonState() != config.DaemonProbeConfirmedDead {
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("The scheduler PID record is present but unverifiable; refusing to start (a second master could result). Remove the stale record manually if you are certain no scheduler is running."))
		os.Exit(4)
	}
}

func isDaemonRunning() bool {
	return config.DaemonRunning()
}

// selfBootTime reads this process's own /proc start time so the PID file
// can record (pid, bootTime) pairs: the probe later proves ownership via
// that pair instead of guessing from the binary name.
func selfBootTime() string {
	raw, err := os.ReadFile(filepath.Join(config.ProcRoot(), "self", "stat"))
	if err != nil {
		return ""
	}
	s := string(raw)
	close := strings.LastIndex(s, ")")
	if close < 0 || close+2 >= len(s) {
		return ""
	}
	fields := strings.Fields(s[close+2:])
	if len(fields) < 20 {
		return ""
	}
	return fields[19]
}

// bootOutcome describes how a detached boot attempt ended.
type bootOutcome int

const (
	bootFailed bootOutcome = iota // child never proved a boot
	// bootAlreadyRunning: the child refused because a live scheduler
	// already owns the state directory. The activation is legitimate —
	// the running master will adopt the freshly written flags — so
	// callers must NOT roll back or flip anything.
	bootAlreadyRunning
	bootOK
)

// lastSpawnedChildPID is the pid of the detached child this process
// started (0 before any spawn). Rollback paths use it to tell a real
// successor daemon — which writes its OWN pid record — apart from our
// own dying child, whose teardown can hold the lifetime lock for
// milliseconds under load.
var lastSpawnedChildPID int

// lastSpawnFenceTransferred records whether the most recent detached boot
// actually handed the scheduler fence to a child. On a Start failure the
// fence never left this process: rollback must NOT try to re-acquire it
// (same process, same flock — a second acquisition would deadlock).
var lastSpawnFenceTransferred bool

// LastSpawnedChildPID reports the pid captured from the most recent
// detached boot attempt in this process.
func LastSpawnedChildPID() int {
	return lastSpawnedChildPID
}

// fenceFDEnv names the inherited scheduler-fence descriptor in a spawned
// child. The parent holds the scheduler flock through the boot; the child
// receives the SAME open file description and closes its duplicate at its
// readiness point, so the fence has an owner at every instant.
const fenceFDEnv = "MINION_FENCE_FD"

func runDetached(fence *os.File) bootOutcome {
	lastSpawnFenceTransferred = false
	exe, err := os.Executable()
	if err != nil {
		fmt.Printf("Failed to get executable path: %v\n", err)
		os.Exit(1)
	}

	// Incarnation token: binds the ack to THIS launch. A retained ack
	// record from an earlier boot — even one whose pid later matches a
	// recycled PID — can never satisfy this launch's readiness check.
	bootToken := newBootToken()
	cmd := exec.Command(exe, "run")
	cmd.Env = append(os.Environ(), daemonSpawnedEnv+"=1", "MINION_BOOT_TOKEN="+bootToken)
	if fence != nil {
		// ExtraFiles start at descriptor 3 in the child. Duplicating the
		// open file description carries the flock: closing the parent's
		// duplicate after Start transfers the fence without a gap.
		cmd.ExtraFiles = []*os.File{fence}
		cmd.Env = append(cmd.Env, fenceFDEnv+"=3")
	}
	setSysProcAttr(cmd)

	logFile, err := os.OpenFile(config.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		fmt.Printf("Failed to open log file: %v\n", err)
		// Carry the error back to the caller so its rollback can flip
		// freshly written flags instead of exiting with them set.
		return bootFailed
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		fmt.Printf("Failed to start daemon: %v\n", err)
		return bootFailed
	}
	lastSpawnedChildPID = cmd.Process.Pid
	if fence != nil {
		// The child's duplicate now owns the fence: hand off here.
		_ = fence.Close()
		lastSpawnFenceTransferred = true
	}

	// Watch the child directly: a child that dies of a crash or nonzero
	// exit without writing its ack must not force the parent to wait out
	// the full readiness window. A clean exit-0 still depends on its ack
	// (the done marker is written just before a normal idle exit), so it
	// can never fast-fail. Process.Wait blocks until exit; the goroutine
	// just parks until then. On success paths the parent exits quickly
	// and the daemon re-parents to init.
	childExit := make(chan int, 1)
	go func() {
		code := 0
		if err := cmd.Wait(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
				if code < 0 {
					code = 1 // signaled / killed: treat as boot failure
				}
			} else {
				code = 1
			}
		}
		childExit <- code
	}()

	// Wait until the freshly started child proves it booted. Readiness is
	// anchored to THIS launch only: the child writes its ack record
	// (<pid> <bootTime> <bootToken> [" done"]) after its store is
	// initialized, and the parent accepts it only when the pid matches the
	// child it just spawned AND the record carries this launch's token —
	// recycled PIDs or retained records from earlier boots can never
	// satisfy it. The ack is deliberately never deleted by the parent:
	// ownership, not file state, decides validity.
	childPid := cmd.Process.Pid
	// Log evidence starts where this launch's child starts writing: an
	// old "Shutting down..." from a previous run must never classify
	// this boot, and rotation mid-window must not hide this run's lines.
	logStart := int64(0)
	if fi, sterr := os.Stat(config.LogPath); sterr == nil {
		logStart = fi.Size()
	}
	pollCap := 300 // ~30s, wide enough for slow boots (large masks.yaml)
	ackOwned := func() (owned bool, done bool) {
		// Only a regular file is evidence; a FIFO at the ack path would
		// block ReadFile forever.
		if fi, err := os.Stat(config.AckPath); err != nil || !fi.Mode().IsRegular() {
			return false, false
		}
		ackBytes, _ := os.ReadFile(config.AckPath)
		fields := strings.Fields(strings.TrimSpace(string(ackBytes)))
		if len(fields) > 0 && fields[len(fields)-1] == "done" {
			fields = fields[:len(fields)-1]
			done = true
		}
		// pid first, THIS launch's token last. The boot-time field is
		// optional: platforms without /proc record pid-only, making the
		// ack "<pid> <token>" rather than "<pid> <bootTime> <token>".
		if len(fields) < 2 || fields[0] != strconv.Itoa(childPid) || fields[len(fields)-1] != bootToken {
			return false, false
		}
		return true, done
	}
	brokenSince := time.Time{}
	for i := 0; i < pollCap; i++ {
		if fi, serr := os.Stat(config.AckPath); serr == nil {
			if !fi.Mode().IsRegular() {
				if brokenSince.IsZero() {
					brokenSince = time.Now()
				} else if time.Since(brokenSince) > 600*time.Millisecond {
					// The child's atomic rename replaces a planted FIFO
					// within milliseconds; a non-regular ack that
					// persists past that race cannot be published to.
					// Roll back and make sure the child we spawned is
					// not left serving unobservably. Wait for the kill
					// to LAND: a caller's rollback may legitimately
					// probe the lifetime lock, and a dying child still
					// holds it for a few milliseconds.
					_ = cmd.Process.Kill()
					select {
					case <-childExit:
					case <-time.After(3 * time.Second):
					}
					return bootFailed
				}
			} else {
				brokenSince = time.Time{}
			}
		} else {
			brokenSince = time.Time{}
		}
		owned, done := ackOwned()
		if owned && done && !config.PIDFilePresent() {
			// Our child acked, marked its normal empty-fleet exit, and
			// cleaned its PID file. Checked before the probe: an exited
			// child is "dead by probe" but a successful idle boot here.
			return bootOK
		}
		if owned { // ack names our child: it reached post-init boot
			// ACTUAL child-exit evidence outranks any probe: a child
			// that has exited — even unreaped, where signal-0 still
			// answers — is not serving. Check the exit channel BEFORE
			// trusting a per-process probe.
			select {
			case code := <-childExit:
				return classifyChildExit(code, true, logStart)
			default:
			}
			// Verify OUR CHILD's process directly, never the PID file:
			// the file can be rewritten (foreign-pid case) after our
			// child is dead, and a foreign record would otherwise
			// classify Alive and fake a boot.
			grade, definitive := config.ProbeProcessPIDGrade(childPid)
			switch {
			case grade == config.DaemonProbeAlive && definitive:
				// Liveness is not readiness when the child has ALREADY
				// declared (or been handed) its death: it will never
				// tick, and reporting Up strands everything queued for
				// it (reviewer: acked child with SIGTERM pending was
				// accepted as ready). A genuine idle-exit race is
				// already handled by the done-marker branch above.
				if config.TerminationPendingFor(childPid) || ackShuttingDownFor(childPid) {
					// The child WE spawned has a SIGTERM/SIGINT already
					// queued (or declared its death): it will never tick.
					// Ask the child itself, never a mutable PID file.
					select {
					case <-childExit:
					case <-time.After(2 * time.Second):
					}
					return bootFailed
				}
				return bootOK
			case grade == config.DaemonProbeConfirmedDead:
				// Acked and now provably dead: the child initialized,
				// then died before serving (crash or SIGTERM). Reap it
				// first — the rollback must never race a teardown that
				// still holds the lifetime lock.
				select {
				case <-childExit:
				case <-time.After(2 * time.Second):
				}
				return bootFailed
			default:
				// Non-definitive liveness (a bare signal 0 answers
				// "alive" for an unreaped zombie) or no per-process
				// probe at all (Windows): the lifetime lock is the only
				// ownership evidence — a dead holder released it at the
				// kernel's hand (flock) or the kernel destroyed the
				// mutex. Ack + still-held lock = the child is serving.
				if config.DaemonLockHeld() && !config.TerminationPendingFor(childPid) && !ackShuttingDownFor(childPid) {
					return bootOK
				}
				// Lock gone: either the child died, or it is in the
				// one legitimate window where the lock is released
				// before the process exits — the normal idle-exit tail
				// (release → write done → exit). Give that tail a beat
				// and let exit evidence decide; anything else is an
				// honest failed boot, never a phantom Up.
				graceDeadline := time.Now().Add(900 * time.Millisecond)
				for {
					if o, d := ackOwned(); o && d && !config.PIDFilePresent() {
						return bootOK
					}
					select {
					case code := <-childExit:
						if o, d := ackOwned(); o && d && !config.PIDFilePresent() {
							return bootOK
						}
						return classifyChildExit(code, true, logStart)
					default:
					}
					if time.Now().After(graceDeadline) {
						return bootFailed
					}
					time.Sleep(50 * time.Millisecond)
				}
			}
		}
		select {
		case code := <-childExit:
			return classifyChildExit(code, owned, logStart)
		default:
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Out of patience: the child never proved a boot. Do not leave it
	// behind to start serving after this parent already decided the
	// activation failed (and the caller may roll its flags back). Wait
	// for the kill to land so the child's lifetime lock is really gone
	// when the rollback probes it.
	_ = cmd.Process.Kill()
	select {
	case <-childExit:
	case <-time.After(3 * time.Second):
	}
	return bootFailed
}

// classifyChildExit turns a definite child exit into a boot outcome. The
// order encodes the evidence hierarchy: adoption (exit 3), then clean
// exits classified from the daemon's own log, then everything else is a
// failed boot. Exit 6 — a spawned child stopped by a signal before it
// could serve — deliberately lands in the failure branch.
// ackShuttingDownFor reports that the boot ack names childPid with the
// shutting-down marker: the child has declared its death in writing.
func ackShuttingDownFor(childPid int) bool {
	b, err := os.ReadFile(config.AckPath)
	if err != nil {
		return false
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return false
	}
	if f[0] != strconv.Itoa(childPid) {
		return false
	}
	return f[len(f)-1] == "shutting-down"
}

func classifyChildExit(code int, owned bool, logStart int64) bootOutcome {
	// The child is definitely gone. Classify by evidence:
	//   - exit 3 with no owned ack: refusal because a PROVEN live
	//     owner answered first (lifetime lock held / probe Alive);
	//   - a clean exit with no owned ack: our daemon may have
	//     finished a normal idle exit (ack lost or unwritable) —
	//     or a gate/orderly-shutdown exit. The daemon's own log
	//     separates them: "Shutting down" means SIGTERM'd after
	//     serving (honest rollback), "Another scheduler" means the
	//     gate adopted a running master (keep flags); otherwise
	//     it idled out after a real boot (silent success);
	//   - every other nonzero exit (incl. 4, coordination
	//     unavailable; 5, unpublishable handshake; 6, signal
	//     shutdown of a spawned child): failed boot, honest rollback;
	//   - exit 0 WITH an owned ack but no done marker: the child
	//     initialized, then terminated orderly (e.g. SIGTERM)
	//     without serving → failed boot (fast, not a timeout).
	if !owned {
		if code == 3 {
			return bootAlreadyRunning
		}
		if code == 0 {
			if fi, serr := os.Stat(config.AckPath); serr == nil && !fi.Mode().IsRegular() {
				// The handshake could never be published (a
				// directory or path sits at the ack). No log
				// line can confirm a boot this parent cannot
				// observe: honest rollback.
				return bootFailed
			}
			return classifyExitZero(logStart)
		}
		return bootFailed
	}
	return bootFailed
}

// idleExitIfStillEmpty decides the normal empty-fleet exit while holding
// the scheduler lock — the same lock every activating writer holds — so a
// concurrent `up` can never land between the emptiness check and the
// done-ack write:
//   - activation wins the race first: the re-check sees a non-empty fleet
//     and the daemon keeps serving;
//   - the daemon wins: done is published atomically (temp+rename, immune to
//     a planted FIFO at the ack path), and the lifetime lock is released
//     BEFORE the scheduler lock returns, so the next writer sees no
//     serving owner and boots a fresh master for its flags.
//
// Returns true when this daemon should exit.
// publishAck writes a handshake record via temp+rename. The temp file is
// opened O_NONBLOCK so a planted FIFO at the temp path fails immediately
// instead of parking the writer in a syscall nobody will ever read.
func publishAck(record string) error {
	tmp := config.AckPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(record)
	cerr := f.Close()
	if werr != nil {
		_ = os.Remove(tmp)
		return werr
	}
	if cerr != nil {
		_ = os.Remove(tmp)
		return cerr
	}
	if err := os.Rename(tmp, config.AckPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func idleExitIfStillEmpty(dbStore *store.Store, pidRecord, bootToken string) bool {
	// Blocking acquisition is deliberate: this wait is what serializes
	// retirement against activation. Every activating writer holds this
	// lock across its flag write and boot, so once we hold it nothing
	// can land between the emptiness re-check and the done-ack. (The
	// TUI retires the daemon OUTSIDE its own locked window, so this
	// wait can never be part of a holder→child→daemon cycle.)
	unlock, err := config.LockScheduler()
	if err != nil {
		// Coordination impossible: an exit could race an activation.
		// Keep serving — a live daemon with nothing to do is harmless,
		// a false "Up" with nothing running is not.
		return false
	}
	defer unlock()

	activeJobs, jerr := dbStore.GetActiveJobs()
	activeMinions, merr := dbStore.GetActiveMinions()
	chainCount, cerr := dbStore.GetChainDataCount()
	queued, qerr := dbStore.GetRunQueue()
	if jerr != nil || merr != nil || cerr != nil || qerr != nil {
		// Unknown state is not an empty fleet: never retire on a read
		// failure (reviewer: these errors were discarded).
		return false
	}
	if len(activeJobs) != 0 || len(activeMinions) != 0 || chainCount != 0 || len(queued) != 0 {
		return false
	}

	if werr := publishAck(pidRecord + " " + bootToken + " done"); werr != nil {
		// Serve on: a daemon that cannot write its exit note still
		// exits honestly; only the handshake visibility is lost.
	}
	// No longer a serving owner from this instant: writers that acquire
	// the scheduler lock after us must boot, not adopt.
	config.ReleaseDaemonLock()
	return true
}

// logContainsSince reports whether the daemon log contains marker in the
// region written since offset (the content this launch's child appended).
// Readiness classification uses the daemon's own log lines as evidence for
// exit shapes that leave no other trace (SIGTERM after serving prints
// "Shutting down..."; the gate's adoption prints "Another scheduler").
// Earlier runs' lines are never evidence about this run.
func logContainsSince(offset int64, marker string) bool {
	return strings.Contains(logEvidenceSince(offset), marker)
}

// logEvidenceSince returns the log text that describes THIS launch: the
// current log from offset when it holds any of our evidence markers, and
// otherwise the rotated files too — rotation during the boot window moves
// this launch's lines into minion.log.1+, leaving the current file empty
// by design. A stale "Shutting down" in an OLD rotation from a previous
// daemon is never evidence about this run, which is why rotated files are
// consulted only when the current window holds no markers at all.
func logEvidenceSince(offset int64) string {
	since := ""
	if b, err := os.ReadFile(config.LogPath); err == nil {
		if offset > 0 && offset <= int64(len(b)) {
			since = string(b[offset:])
		} else {
			since = string(b)
		}
	}
	if hasBootEvidence(since) {
		return since
	}
	var rot strings.Builder
	for i := 1; i <= 3; i++ {
		if rb, rerr := os.ReadFile(fmt.Sprintf("%s.%d", config.LogPath, i)); rerr == nil {
			rot.Write(rb)
		}
	}
	combined := rot.String() + since
	if hasBootEvidence(combined) {
		return combined
	}
	return since
}

func hasBootEvidence(s string) bool {
	return strings.Contains(s, "Starting master task engine") ||
		strings.Contains(s, "Shutting down") ||
		strings.Contains(s, "Another scheduler") ||
		strings.Contains(s, "Scheduler coordination unavailable")
}

// classifyExitZero classifies a child that exited 0 without a matching
// ack, using the daemon's own log lines IN ORDER: whichever marker the
// child printed FIRST describes how its life began. "Starting master"
// before anything else means it really did serve (an idle exit after
// boot). Shutdown or coordination lines before any start were failures.
func classifyExitZero(offset int64) bootOutcome {
	ev := logEvidenceSince(offset)
	start := strings.Index(ev, "Starting master task engine")
	best := len(ev)
	kind := ""
	consider := func(ix int, k string) {
		if ix >= 0 && ix < best {
			best = ix
			kind = k
		}
	}
	consider(strings.Index(ev, "Shutting down"), "shut")
	consider(strings.Index(ev, "Another scheduler"), "another")
	consider(strings.Index(ev, "Scheduler coordination unavailable"), "coord")
	if kind == "" {
		// No marker at all: an orderly exit of a booted child (its
		// lines may have been lost entirely). Silent success matches
		// the historical idle-exit signature.
		return bootOK
	}
	if start >= 0 && start < best {
		return bootOK
	}
	if kind == "another" {
		return bootAlreadyRunning
	}
	return bootFailed
}

// acquireSchedulerLockBounded polls TryLockScheduler until the deadline.
// An error means coordination is impossible (e.g. the lock path is not a
// lockable file); busy past the budget means some process is stuck
// mid-transition. Callers refuse in both cases instead of proceeding
// unfenced.
func acquireSchedulerLockBounded(wait time.Duration) (unlock func(), acquired bool, err error) {
	deadline := time.Now().Add(wait)
	for {
		unlock, ok, err := config.TryLockScheduler()
		if err != nil {
			return nil, false, err
		}
		if ok {
			return unlock, true, nil
		}
		if time.Now().After(deadline) {
			return nil, false, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// acquireSchedulerFenceBounded polls TryLockSchedulerFile until the
// deadline, returning the locked handle itself so it can be handed to a
// spawned child.
func acquireSchedulerFenceBounded(wait time.Duration) (fence *os.File, ok bool, err error) {
	deadline := time.Now().Add(wait)
	for {
		f, acquired, ferr := config.TryLockSchedulerFile()
		if ferr != nil {
			return nil, false, ferr
		}
		if acquired {
			return f, true, nil
		}
		if time.Now().After(deadline) {
			return nil, false, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func queueMinionRun(filename string) {
	if !strings.HasSuffix(filename, ".yaml") && !strings.HasSuffix(filename, ".yml") {
		filename += ".yaml"
	}

	m, err := config.LoadMinion(filename)
	if err != nil {
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Error loading minion: %v", err)))
		os.Exit(1)
	}

	if m.Enabled != nil && !*m.Enabled {
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("This minion is disabled in its YAML. Remove 'enabled: false' to run it.")))
		os.Exit(1)
	}

	dbStore, err := store.InitStore(config.DBPath)
	if err != nil {
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("DB Error: %v", err)))
		os.Exit(1)
	}
	defer dbStore.Close()

	// Fence the queue-write + daemon boot under the scheduler lock the
	// same way `up` does. Bounded: coordinators hold this lock only for
	// milliseconds, so a long wait means coordination is broken and the
	// honest answer is a refusal BEFORE anything is queued or spawned.
	fence, ok, lockErr := acquireSchedulerFenceBounded(5 * time.Second)
	if lockErr != nil {
		fmt.Fprintln(os.Stderr, "Warning: scheduler lock unavailable; declining to run (coordination is impossible).")
		os.Exit(1)
	}
	if !ok {
		fmt.Fprintln(os.Stderr, "Warning: scheduler lock busy; declining to run (another process is mid-transition).")
		os.Exit(1)
	}
	defer func() {
		if fence != nil {
			_ = fence.Close()
		}
	}()

	// Re-reconcile INSIDE the lock: the scheduler may have died between
	// the pre-run hook and this acquisition, and the daemon booted below
	// must not serve schedules from before that death.
	if reverted, rerr := reconcileStaleSchedules(dbStore, config.VerifiedDeadState); rerr != nil {
		fmt.Fprintf(os.Stderr, "Scheduler state could not be repaired (%v); refusing to run. Use `minion up` to re-schedule.\n", rerr)
		os.Exit(1)
	} else if reverted > 0 {
		fmt.Fprintf(os.Stderr, "Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.\n", reverted)
	}

	// One request generation per invocation: its outcome is keyed by this
	// id, so a later retry of the same minion cannot erase the result this
	// waiter has not read yet.
	requestID := store.NewRunRequestID()
	// Evidence window for schedulers that cannot record outcomes: only lines
	// appended AFTER this point can describe THIS request.
	logOffset := int64(0)
	if fi, statErr := os.Stat(config.LogPath); statErr == nil {
		logOffset = fi.Size()
	}
	queueTime := time.Now()
	if err := dbStore.QueueRunRequest(m.Filename, requestID); err != nil {
		fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render(fmt.Sprintf("Failed to queue run: %v", err)))
		os.Exit(1)
	}

	successStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("42")).Bold(true)

	displayName := strings.TrimSuffix(m.Filename, ".yaml")
	displayName = strings.TrimSuffix(displayName, ".yml")
	fmt.Printf("%s\n", successStyle.Render(fmt.Sprintf("Running %s...", displayName)))

	// A SIGTERM pending on the recorded daemon means it is dying but has
	// not acted yet. The queue insert above is what must survive: if the
	// daemon's last tick drains it, fine; if it exits first, the boot
	// below starts a fresh scheduler for it. Waiting ONLY here — after
	// the work is recorded — never loses the run and never adopts a
	// corpse. The wait targets the LIFETIME LOCK, which is released at
	// process exit; a proven-owner predicate goes false only then too,
	// but a dying daemon in its shutdown window still answers "running"
	// to a name lookup — the lock is the signal that the door is shut.
	// The queue insert is durable; the ONLY proof a running scheduler
	// will actually serve it is a CLAIM (rows are deleted from run_queue
	// when claimed). A daemon in its shutdown window still answers
	// "running" — its SIGTERM may already be consumed and it will never
	// tick again. So give any present scheduler a short claim window;
	// then, if the job is still unclaimed and no scheduler runs, boot
	// one for it. If a healthy scheduler is merely slow, a boot here
	// collides on the daemon lifetime lock and stands down harmlessly.
	// The insert above is durable and the transition it guarded is done:
	// release the scheduler fence BEFORE waiting on any scheduler. A
	// daemon advancing toward the claim takes the same fence at tick
	// entry; holding it through the wait fences the very claimant we
	// are waiting for (a 5s mutual stall, after which the item is
	// stranded exactly as before).
	if fence != nil {
		_ = fence.Close()
		fence = nil
	}

	if isDaemonRunning() {
		// Eligibility is re-evaluated on EVERY iteration: a shutdown can
		// be declared after this window starts (reviewer's late-term
		// case). A healthy-but-slow scheduler gets 5s; once ANY declared
		// shutdown is observed, the window extends to the drain budget so
		// the decision is taken against the truth that follows it.
		healthyDeadline := time.Now().Add(5 * time.Second)
		deadline := healthyDeadline
		// The drain budget is fixed ONCE, as an absolute deadline. Extending
		// it on every poll made "45 seconds" unbounded (reviewer: a caller
		// waited 120 s and then mistook row expiry for a claim).
		var drainDeadline time.Time
		for time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
			if rc, reason, decided := resolveRequest(dbStore, m.Filename, requestID, m.Name, queueTime, logOffset); decided {
				if rc != 0 {
					reportRequestCode(rc, reason)
				}
				return
			}
			if config.DaemonDying() && drainDeadline.IsZero() {
				drainDeadline = time.Now().Add(45 * time.Second)
				if drainDeadline.After(deadline) {
					deadline = drainDeadline
				}
			}
			if !isDaemonRunning() {
				break
			}
		}
		if rc, reason, decided := resolveRequest(dbStore, m.Filename, requestID, m.Name, queueTime, logOffset); decided {
			if rc != 0 {
				reportRequestCode(rc, reason)
			}
			return
		}
		// Undecided after the window. The row's fate decides the message,
		// but none of these is a claim: only a recorded outcome or an
		// observed start is.
		present, _, currentID, qerr := dbStore.QueuedRequestState(m.Filename)
		switch {
		case qerr == nil && present && currentID != requestID:
			reportRequest("a newer request replaced it before a scheduler claimed it")
		case qerr == nil && !present:
			reportRequest("the scheduler removed it from the queue without dispatching or running it")
		}
	}

	if !isDaemonRunning() {
		// Re-acquire the fence for the boot transition only.
		fence2, ok2, err2 := acquireSchedulerFenceBounded(5 * time.Second)
		if err2 != nil || !ok2 {
			// The row is durable, but this invocation did not execute it
			// and did not hand it off: exit nonzero (reviewer: bare
			// returns reported success with the item still queued).
			fmt.Fprintln(os.Stderr, "Warning: scheduler lock busy; the queued run stays queued for the next scheduler. Nothing was executed.")
			os.Exit(1)
		}
		fence = fence2
		// The owner may have died AFTER the first in-fence reconcile —
		// while this process was stalled on output or waiting in the
		// claim window. A fresh boot loads every Up flag it finds; any
		// stale row must be flipped Down under THIS fence first, so the
		// new master registers only the intent this invocation carries.
		// One policy for every launcher: VerifiedDeadState. Orderly
		// exits clear their own rows, so only a provably dead record —
		// never the mere existence of artifacts — authorizes a clear.
		if _, rerr := reconcileStaleSchedules(dbStore, config.VerifiedDeadState); rerr != nil {
			fmt.Fprintf(os.Stderr, "Scheduler state could not be repaired (%v); refusing to boot. The queued run stays queued for the next scheduler.\n", rerr)
			os.Exit(1)
		}
		switch runDetached(fence) {
		case bootOK:
			// start confirmed
		case bootAlreadyRunning:
			// A live master surfaced during the boot window; it adopts
			// the queued run on its next tick.
			fmt.Println("Another scheduler is already running; the queued run stays queued for it.")
		default:
			fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("Scheduler daemon failed to confirm startup. The queued run stays queued and will execute on the next successful start."))
			os.Exit(1)
		}
		// Boot readiness is not a request claim (reviewer: two sequential
		// cold runs both exited 0 with one execution). The same
		// request-scoped contract applies here: wait for THIS request's
		// outcome, and fail if the scheduler we just started never took it.
		bootDeadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(bootDeadline) {
			if rc, reason, decided := resolveRequest(dbStore, m.Filename, requestID, m.Name, queueTime, logOffset); decided {
				if rc != 0 {
					reportRequestCode(rc, reason)
				}
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		fmt.Fprintln(os.Stderr, "The scheduler was started but did not take the queued run; it stays queued. Nothing was executed by this invocation.")
		os.Exit(1)
	} else {
		// A scheduler is running but did NOT claim our item within the
		// window. Reporting success would be a phantom: fail explicitly
		// and leave the request queued, where the next tick can still
		// pick it up.
		if config.DaemonDying() {
			fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("A shutting-down scheduler did not take the queued run; it stays queued. Retry once the scheduler exits."))
		} else {
			fmt.Println(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("The scheduler did not claim the queued run; it stays queued for the next tick. Nothing was executed by this invocation."))
		}
		os.Exit(1)
	}
}

// queuedRunEvidence is what an uninstrumented scheduler leaves behind.
// Dispatch, admission refusal and execution are DIFFERENT events: the
// trigger line is written before the admission check (53cf57b run.go:397 vs
// 441-445), so it cannot stand for execution.
type queuedRunEvidence struct {
	executed   bool // the pipeline started: active_jobs row newer than the request, or a completion line
	dispatched bool // the trigger line was written
	skipped    bool // admission refused: "already actively running"
}

// logEvidenceAfter scans only what the product log gained after logOffset,
// so nothing written before this request can be mistaken for it.
func logEvidenceAfter(name string, logOffset int64) (dispatched, skipped, finished bool) {
	f, err := os.Open(config.LogPath)
	if err != nil {
		return false, false, false
	}
	defer f.Close()
	if _, err := f.Seek(logOffset, io.SeekStart); err != nil {
		return false, false, false
	}
	buf, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	needle := "(" + name + ")"
	for _, line := range strings.Split(string(buf), "\n") {
		if !strings.Contains(line, needle) {
			continue
		}
		switch {
		case strings.Contains(line, "manual execution"):
			dispatched = true
		case strings.Contains(line, "Skipping execution"):
			skipped = true
		case strings.Contains(line, "Finished in") || strings.Contains(line, "Failed:"):
			finished = true
		}
	}
	return dispatched, skipped, finished
}

// collectEvidence answers "did anything happen, and was it execution?" for a
// request whose row is gone.
//
// The trigger line is the DISPATCH RECEIPT for this request: it is written
// when the scheduler takes the queued row. Everything downstream of it —
// admission refusal, a start, a completion — describes a dispatch, and only
// a dispatch can describe ours. Execution evidence with NO dispatch line is
// some other run of the same minion (a job already in flight finishing
// inside our window), and counting it made a request that was never
// dispatched report success (reviewer: drop-during-prior).
func collectEvidence(dbStore *store.Store, filename, name string, since time.Time, logOffset int64) queuedRunEvidence {
	dispatched, skipped, finished := logEvidenceAfter(name, logOffset)
	executed := finished || dbStore.RunStartedSince(filename, since)
	return queuedRunEvidence{executed: executed, dispatched: dispatched, skipped: skipped}
}

// resolveRequest decides a queued request's fate from evidence about THAT
// request. It returns an exit code, a reason, and whether it is decided:
//
//	0  a scheduler took it AND its execution was observed (or recorded)
//	1  it did not run (rejected, superseded, expired, refused, or dropped)
//	4  it was taken but execution cannot be confirmed (unverifiable)
func resolveRequest(dbStore *store.Store, filename, requestID, name string, since time.Time, logOffset int64) (rc int, reason string, decided bool) {
	if outcome, detail, ok, err := dbStore.QueuedRunOutcome(requestID); err == nil && ok {
		switch outcome {
		case "claimed":
			return 0, "", true
		case "superseded":
			return 1, "a newer request for this minion replaced it before a scheduler claimed it", true
		default:
			if detail == "" {
				detail = "the scheduler rejected the request"
			}
			return 1, detail, true
		}
	}
	present, fresh, currentID, qerr := dbStore.QueuedRequestState(filename)
	if qerr != nil {
		return 0, "", false
	}
	if present && currentID == requestID && !fresh {
		return 1, "it expired before any scheduler claimed it", true
	}
	if present {
		return 0, "", false
	}
	// The row is gone and no outcome was recorded: an older scheduler took
	// it. Only a dispatch of THIS request may be reported as success, and an
	// explicit refusal outranks any execution evidence we cannot attribute:
	// a refusal is addressed to our dispatch, a completion is not.
	ev := collectEvidence(dbStore, filename, name, since, logOffset)
	switch {
	case !ev.dispatched:
		return 1, "the scheduler removed it from the queue without dispatching it", true
	case ev.skipped:
		return 1, "a run of this minion was already in progress; this request started nothing", true
	case ev.executed:
		return 0, "", true
	default:
		return 4, "the scheduler dispatched it but this build cannot confirm it ran", true
	}
}

// reportRequest prints the reason a request did not run and exits nonzero.
func reportRequest(reason string) {
	fmt.Fprintf(os.Stderr, "The queued run was not executed: %s.\n", reason)
	os.Exit(1)
}

// reportRequestCode exits with the code that matches the evidence: 1 when the
// request provably did not run, 4 when it was taken but this build cannot
// confirm the outcome (the code `run -d` already uses for an unverifiable
// record). Never 0 without evidence of execution.
func reportRequestCode(rc int, reason string) {
	if rc == 4 {
		fmt.Fprintf(os.Stderr, "Unconfirmed: %s. Check `minion list` and the logs before assuming it ran.\n", reason)
		os.Exit(4)
	}
	reportRequest(reason)
}

func logMessage(level, minionName, msg string) {
	colorRenderer := lipgloss.NewRenderer(os.Stdout)
	colorRenderer.SetColorProfile(termenv.TrueColor)

	timeStr := colorRenderer.NewStyle().Foreground(lipgloss.Color("240")).Render(time.Now().Format("2006-01-02 15:04:05"))

	levelStyle := colorRenderer.NewStyle().Bold(true)
	switch level {
	case "INFO":
		levelStyle = levelStyle.Foreground(lipgloss.Color("39"))
	case "WARN":
		levelStyle = levelStyle.Foreground(lipgloss.Color("214"))
	case "ERROR":
		levelStyle = levelStyle.Foreground(lipgloss.Color("9"))
	case "SUCCESS":
		levelStyle = levelStyle.Foreground(lipgloss.Color("42"))
	}

	nameStyle := colorRenderer.NewStyle().Foreground(lipgloss.Color("250"))

	fmt.Printf("%s %s %s: %s\n",
		timeStr,
		levelStyle.Render(fmt.Sprintf("[%s]", level)),
		nameStyle.Render(fmt.Sprintf("(%s)", minionName)),
		msg,
	)
}

func runDaemon() {
	// The parent that spawned this child passes a per-launch token used in
	// the ack record; direct invocations simply boot without one.
	bootToken := os.Getenv("MINION_BOOT_TOKEN")

	// Direct invocations reconcile HERE, under the scheduler lock,
	// before claiming the directory: the pre-run hook ran before this
	// process finished loading config, so a master that died in that
	// window would otherwise have its stale flags resurrected by the
	// daemon booted below. Spawned children skip it (their parent
	// already reconciled inside the same lock).
	if !daemonSpawnedThisProcess && !transitionThisProcess {
		if unlock, ok, lockErr := config.TryLockScheduler(); lockErr == nil && ok {
			if reStore, rerr := store.InitStore(config.DBPath); rerr == nil {
				if reverted, rerr := reconcileStaleSchedules(reStore, config.VerifiedDeadState); rerr != nil {
					reStore.Close()
					unlock()
					fmt.Fprintf(os.Stderr, "Scheduler state could not be repaired (%v); refusing to start. Use `minion up` to re-schedule.\n", rerr)
					os.Exit(1)
				} else if reverted > 0 {
					fmt.Fprintf(os.Stderr, "Scheduler was offline: %d minion(s) reverted from Up to Down. Use `minion up` to re-schedule.\n", reverted)
				}
				reStore.Close()
			}
			unlock()
		}
	}

	// One scheduler owns a state directory for its whole lifetime. The
	// kernel releases this flock when the holder dies (even SIGKILL), so
	// a lost or unreadable PID file can never allow a second master.
	// Exit codes are evidence for the spawn parent: 4 = coordination
	// unavailable (an honest failure, never an adoption), 3 = a proven
	// live owner exists (contention).
	held, err := config.TryAcquireDaemonLock()
	if err != nil {
		fmt.Println("Scheduler lock unavailable; refusing to boot without coordination.")
		os.Exit(4)
	}
	if !held {
		fmt.Println("Another scheduler daemon already owns this state directory. Not starting a second one.")
		os.Exit(3)
	}
	// This generation owns the lock from here on: a request left by an
	// earlier ask must not shut it down, and a scheduler that was never
	// running must not have its ask applied to a later one.
	config.ClearStopRequest()

	// Direct invocations must not run without coordination: every fleet
	// sync and idle-exit decision takes the scheduler lock, and a daemon
	// that cannot take it would schedule flags it can never safely
	// repair. A child spawned by a lock-holding parent (up / run / TUI)
	// inherits coordination from that parent and skips this gate.
	if !daemonSpawnedThisProcess {
		if unlock, ok, lockErr := config.TryLockScheduler(); lockErr != nil || !ok {
			fmt.Println("Scheduler coordination unavailable (scheduler lock held or unopenable); refusing to start.")
			os.Exit(4)
		} else {
			unlock()
		}
	}

	pidRecord := fmt.Sprintf("%d", os.Getpid())
	if bootTime := selfBootTime(); bootTime != "" {
		pidRecord = fmt.Sprintf("%d %s", os.Getpid(), bootTime)
	}
	if err := os.WriteFile(config.PIDPath, []byte(pidRecord), 0644); err != nil {
		fmt.Printf("Warning: Failed to write PID file: %v\n", err)
	}
	defer os.Remove(config.PIDPath)

	timeStr := lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render(time.Now().Format("2006-01-02 15:04:05"))
	fmt.Printf("%s %s\n", timeStr, lipgloss.NewStyle().Foreground(lipgloss.Color("39")).Bold(true).Render("Starting master task engine..."))

	_ = os.MkdirAll(config.LogsDir, 0755)

	dbStore, err := store.InitStore(config.DBPath)
	if err != nil {
		fmt.Printf("Failed to initialize store: %v\n", err)
		os.Exit(1)
	}
	defer dbStore.Close()

	// Essential cleanup happens BEFORE the handshake. A scheduler that
	// booted over an undeletable orphaned job row would dequeue work and
	// silently skip it as "already running" while claiming readiness — so
	// cleanup failure is a failed boot, never a warning.
	if err := dbStore.ClearActiveJobs(); err != nil {
		fmt.Fprintf(os.Stderr, "Scheduler boot: orphaned job records could not be cleared (%v); refusing to serve.\n", err)
		_ = dbStore.Close()
		_ = os.Remove(config.PIDPath)
		config.ReleaseDaemonLock()
		os.Exit(7)
	}
	if err := dbStore.ClearAbortQueue(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: the abort queue could not be cleared: %v\n", err)
	}

	// Boot handshake: the store is up and the fleet is about to be
	// synced. Written only AFTER initialization so a child that dies
	// during setup never acks a failed boot. Deliberately NOT removed
	// here — the parent validates ownership (its own child's pid +
	// token), never by presence alone, and the ` done` marker below
	// marks a normal empty-fleet exit.
	ackRecord := pidRecord + " " + bootToken
	// Publish atomically via temp+rename: this never blocks on a
	// planted FIFO at the ack path (rename replaces whatever is there),
	// and a rename failure means the handshake cannot exist at all. A
	// scheduler whose boot can never be confirmed is an invisible
	// scheduler — refuse to serve rather than lie in either direction.
	ackTmp := config.AckPath + ".tmp"
	ackErr := publishAck(ackRecord)
	if ackErr != nil {
		if fi, terr := os.Stat(ackTmp); terr == nil && !fi.Mode().IsRegular() {
			// The temp path itself is a FIFO or directory: no handshake
			// can EVER be published from this state directory. A boot
			// no parent can ever confirm is not a boot — refuse fast
			// (exit 5, distinct from adoption/coordination failures).
			fmt.Fprintf(os.Stderr, "Scheduler boot handshake cannot be published (%v); refusing to serve.\n", ackErr)
			os.Exit(5)
		}
		if daemonSpawnedThisProcess {
			// A SPAWNED child that cannot publish its handshake must
			// not serve: its launcher cannot confirm the boot, will
			// treat it as failed and kill it — and until then it is an
			// adoptable owner any concurrent `up` may trust, only to
			// watch it die. Refuse to serve at all (exit 5, the
			// distinct unpublishable-handshake code). The leading
			// phrase is the operator-visible marker for a boot whose
			// handshake could not be recorded.
			fmt.Fprintf(os.Stderr, "Warning: failed to publish boot ack: %v; refusing to serve.\n", ackErr)
			os.Exit(5)
		}
		// Direct invocation: a working scheduler is not made better by
		// dying; it simply runs without a handshake.
		fmt.Fprintf(os.Stderr, "Warning: failed to publish boot ack: %v\n", ackErr)
	}

	// Boot is proven from here on (or this process is about to die): the
	// scheduler fence handed over by the spawn parent has done its job —
	// close the inherited descriptor so readers and the idle-exit path can
	// take the scheduler lock again.
	if v := os.Getenv(fenceFDEnv); v != "" {
		os.Unsetenv(fenceFDEnv)
		if n, aerr := strconv.Atoi(v); aerr == nil {
			if f := os.NewFile(uintptr(n), "sched-fence"); f != nil {
				_ = f.Close()
			}
		}
	}

	daemonCtx, daemonCancel := context.WithCancel(context.Background())
	defer daemonCancel()

	// 1-second Loop
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Keep track of internal cron schedules
	c := cron.New()
	c.Start()
	defer c.Stop()

	// Track what we have scheduled to avoid duplicates
	scheduledJobs := make(map[string]cron.EntryID)

	activeCancels := &sync.Map{}

	emptyTicks := 0 // consecutive empty observations (see below)
	for {
		select {
		case <-ticker.C:
			// An unverified `down` cannot prove which process owns the
			// lifetime lock, so it asks instead of signalling. Honour the
			// ask through the SAME shutdown path as SIGTERM (declare,
			// drain, release) rather than a second, weaker exit.
			if config.ConsumeStopRequest(os.Getpid(), bootToken) {
				// Recheck pending work at CONSUMPTION time, not only when
				// the ask was issued: work can arrive in between, and a
				// scheduler that stops under a fresh queue strands it.
				if pending, qerr := dbStore.GetRunQueue(); qerr == nil && len(pending) > 0 {
					logMessage("WARN", "scheduler", "Stop request deferred: queued work is waiting.")
					continue
				}
				select {
				case sigChan <- syscall.SIGTERM:
				default:
				}
				continue
			}
			syncFleet(daemonCtx, dbStore, c, scheduledJobs, activeCancels)
			ranWork := processRunQueue(daemonCtx, dbStore, activeCancels)
			if !ranWork {
				processChainQueue(daemonCtx, dbStore, activeCancels)
			}
			processAbortQueue(dbStore, activeCancels)

			if !ranWork {
				// Idle exit requires TWO consecutive empty observations:
				// a daemon that just booted must survive long enough for
				// the activation that woke it (or a racing `up`) to land.
				// Then decide UNDER the scheduler lock so a concurrent
				// activation can never interleave between the emptiness
				// check and the done-ack write.
				emptyTicks++
				if emptyTicks >= 2 {
					if idleExitIfStillEmpty(dbStore, pidRecord, bootToken) {
						return
					}
					// Fleet became non-empty under the lock: activity.
					emptyTicks = 0
				}
			} else {
				emptyTicks = 0
			}
		case <-sigChan:
			// Stop FUTURE occurrences first. The cron library runs its
			// own timer goroutine, so draining in this select case left
			// scheduled jobs firing during shutdown: a job ran one
			// minute after `down` was requested (reviewer: round15
			// drain cron-after-down). c.Stop() lets in-flight runs
			// finish and starts no new ones.
			c.Stop()
			// Declare the death on record BEFORE draining: from this
			// instant the scheduler must never be adopted, queued onto
			// or handed new flags, even though it still answers probes
			// until the process actually exits. The marker shares this
			// generation's pid + boot token so only THIS daemon's death
			// is declared.
			if verr := publishAck(pidRecord + " " + bootToken + " shutting-down"); verr != nil {
				fmt.Fprintf(os.Stderr, "Warning: could not record shutdown state: %v\n", verr)
			}
			fmt.Println()
			fmt.Printf("%s %s\n", lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render(time.Now().Format("2006-01-02 15:04:05")), lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("Shutting down... waiting for running tasks to finish"))
			// The line above is a promise: actually keep it. A queued
			// run claimed in the last tick is in flight as a goroutine;
			// exiting under it silently loses work an operator asked
			// for. Wait (bounded) for those registrations to clear.
			drainDeadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(drainDeadline) {
				active := 0
				activeCancels.Range(func(k, v any) bool { active++; return true })
				if active == 0 {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			// No scheduler will serve this directory after this exit:
			// leave generation-bound evidence by CLEARING OUR OWN ROWS
			// under the scheduler fence (reviewer: orderly exit must not
			// leave "Up" rows that only a heuristic could ever explain).
			// Read-only commands never need to infer anything later.
			clearOwnFleetOnExit()
			// A spawned child stopped by a signal did NOT idle out: its
			// exit must never be classified as a clean empty-fleet
			// completion. "Starting" followed by "Shutting down" in the
			// log is every orderly death, including this one — only the
			// exit code can tell them apart. Exit 6 is that signature;
			// direct invocations keep the polite exit 0.
			if daemonSpawnedThisProcess {
				// os.Exit skips deferred cleanup: remove the record this
				// process wrote and hand the lifetime lock back BEFORE
				// dying, so the next reader sees a directory with no
				// owner rather than a PID record pointing at a corpse.
				_ = dbStore.Close()
				_ = os.Remove(config.PIDPath)
				config.ReleaseDaemonLock()
				os.Exit(6)
			}
			return
		}
	}
}

// clearOwnFleetOnExit records the truth a dying scheduler leaves behind:
// with no process left to serve them, no schedule can be Up. Runs under a
// BOUNDED scheduler fence (never blocks an exit on a stuck fence) and is
// best-effort: a failure here changes nothing about the exit itself.

func clearOwnFleetOnExit() {
	unlock, acquired, err := config.TryLockScheduler()
	if err != nil || !acquired {
		return
	}
	defer unlock()
	dbStore, derr := store.InitStore(config.DBPath)
	if derr != nil {
		return
	}
	defer dbStore.Close()
	// Clear ONLY the rows this generation adopted. A successor activated
	// while we drained already wrote its own row (owned by the activating
	// CLI) and may already be booting; wiping every active row here killed
	// work the successor had told the user was scheduled (reviewer:
	// write-term).
	if owned, aerr := dbStore.GetOwnedActiveMinions(os.Getpid()); aerr == nil {
		for _, name := range owned {
			_ = dbStore.SetMinionStatus(name, false)
		}
	}
	_ = dbStore.ClearActiveJobs()
}

func syncFleet(ctx context.Context, dbStore *store.Store, c *cron.Cron, scheduledJobs map[string]cron.EntryID, activeCancels *sync.Map) {
	minions, err := config.LoadAllMinions()
	if err != nil {
		return
	}

	// Build map of currently desired active minions
	desired := make(map[string]*config.MinionConfig)
	for _, m := range minions {
		if m.Enabled != nil && !*m.Enabled {
			continue // Drafts are ignored completely
		}
		if dbStore.GetMinionStatus(m.Filename) {
			desired[m.Filename] = m
		}
	}
	// Adopt the rows we serve: from now on THIS generation is the one
	// responsible for clearing them when it exits.
	if len(desired) > 0 {
		names := make([]string, 0, len(desired))
		for name := range desired {
			names = append(names, name)
		}
		_ = dbStore.AdoptMinions(os.Getpid(), names)
	}

	// 1. Remove jobs that are no longer desired or got disabled
	for filename, entryID := range scheduledJobs {
		if _, ok := desired[filename]; !ok {
			c.Remove(entryID)
			delete(scheduledJobs, filename)
			logMessage("INFO", filename, "Unscheduled minion.")
		}
	}

	// 2. Add jobs that are desired but not scheduled yet
	for filename, m := range desired {
		if _, ok := scheduledJobs[filename]; !ok {
			sched := engine.ExtractSchedule(m)
			cronExpr, err := engine.ParseToCron(sched)
			if err != nil || cronExpr == "" {
				continue
			}

			targetMinion := m // capture for closure
			entryID, err := c.AddFunc(cronExpr, func() {
				executeMinion(ctx, dbStore, targetMinion, "cron", activeCancels)
			})
			if err == nil {
				scheduledJobs[filename] = entryID
				logMessage("INFO", targetMinion.Name, fmt.Sprintf("Scheduled -> %s", cronExpr))
			}
		}
	}
}

func processRunQueue(ctx context.Context, dbStore *store.Store, activeCancels *sync.Map) bool {
	queue, err := dbStore.GetRunQueueEntries()
	if err != nil || len(queue) == 0 {
		return false
	}

	spawned := false
	for _, entry := range queue {
		filename, requestID := entry.Filename, entry.RequestID
		m, err := config.LoadMinion(filename)
		if err != nil {
			// The request can never execute. Record the refusal so the
			// waiting client fails; deleting the row silently made it
			// report success for work that was dropped.
			logMessage("WARN", filename, fmt.Sprintf("Queued run rejected: %v", err))
			_ = dbStore.RejectQueuedRun(filename, requestID, "the minion configuration could not be loaded")
			continue
		}
		// A queued run is consent for the job AS CONFIGURED NOW. If the
		// operator disabled it while the request waited, executing it
		// would resurrect work they explicitly turned off (reviewer:
		// round15 aged-disabled). Drop the stale intent — and say so to
		// the client instead of letting the row's disappearance look
		// like a claim.
		if m.Enabled != nil && !*m.Enabled {
			logMessage("WARN", m.Name, "Queued run dropped: the job is disabled.")
			_ = dbStore.RejectQueuedRun(filename, requestID, "the job is disabled in its YAML")
			continue
		}
		// Register the in-flight marker BEFORE the durable claim: a SIGTERM
		// landing between the claim and the goroutine would otherwise find
		// no in-flight work and exit under a claimed-but-unstarted run.
		claimKey := m.Filename + "#claim"
		activeCancels.Store(claimKey, func() {})
		// The claim is DURABLE and must match exactly one generation before
		// anything is dispatched. A denied or unmatched delete leaves the
		// request queued for the next tick and starts nothing — dispatching
		// first made a refused claim run the job on every tick (reviewer:
		// delete-abort).
		claimed, cerr := dbStore.ClaimRun(filename, requestID)
		if cerr != nil || !claimed {
			activeCancels.Delete(claimKey)
			logMessage("WARN", m.Name, "Queued run kept for the next tick: its claim could not be committed.")
			continue
		}
		logMessage("INFO", m.Name, "Triggering immediate manual execution from queue.")
		go func(name string, mm *config.MinionConfig) {
			defer activeCancels.Delete(claimKey)
			executeMinion(ctx, dbStore, mm, "manual", activeCancels)
		}(m.Filename, m)
		spawned = true
	}
	return spawned
}

func processChainQueue(ctx context.Context, dbStore *store.Store, activeCancels *sync.Map) {
	minions, err := dbStore.GetChainDataMinions()
	if err != nil || len(minions) == 0 {
		return
	}
	activeJobs, _ := dbStore.GetActiveJobs()
	for _, fn := range minions {
		if activeJobs[fn] {
			continue
		}
		m, err := config.LoadMinion(fn)
		if err != nil {
			continue
		}
		go executeMinion(ctx, dbStore, m, "chain", activeCancels)
	}
}

func processAbortQueue(dbStore *store.Store, activeCancels *sync.Map) {
	queue, err := dbStore.GetAbortQueue()
	if err != nil || len(queue) == 0 {
		return
	}

	for _, filename := range queue {
		if cancel, ok := activeCancels.Load(filename); ok {
			logMessage("WARN", filename, "Aborting active execution due to user request.")
			cancel.(context.CancelFunc)()
			activeCancels.Delete(filename)
		}
		_ = dbStore.DequeueAbort(filename)
	}
}

func executeMinion(ctx context.Context, dbStore *store.Store, m *config.MinionConfig, triggerType string, activeCancels *sync.Map) {
	activeJobs, _ := dbStore.GetActiveJobs()
	if activeJobs[m.Filename] {
		logMessage("WARN", m.Name, "Skipping execution: minion is already actively running.")
		return
	}

	displayFile := strings.TrimSuffix(m.Filename, ".yaml")
	displayFile = strings.TrimSuffix(displayFile, ".yml")
	minionLogPath := filepath.Join(config.LogsDir, displayFile+".log")

	os.Remove(minionLogPath)
	minionLogFile, err := os.OpenFile(minionLogPath, os.O_CREATE|os.O_WRONLY, 0666)
	if err != nil {
		logMessage("ERROR", m.Name, fmt.Sprintf("Failed to open log file: %v", err))
		return
	}
	defer minionLogFile.Close()

	fileRenderer := lipgloss.NewRenderer(minionLogFile)
	fileRenderer.SetColorProfile(termenv.TrueColor)

	stepStyle := fileRenderer.NewStyle().Bold(true).Width(15).Align(lipgloss.Right).MarginRight(2)
	neutralColor := lipgloss.Color("240")
	urlRe := regexp.MustCompile(`https?://[^\s` + "`" + `]+`)
	btRe := regexp.MustCompile("`([^`]*)`")

	// Set a reasonable absolute max timeout for any minion execution
	runCtxTimeout, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()

	activeCancels.Store(m.Filename, cancel)
	defer activeCancels.Delete(m.Filename)

	runCtx := &engine.RunContext{
		Store: dbStore,
		OnStep: func(step, details string, isError bool) {
			if step == "" {
				fmt.Fprintln(minionLogFile)
				return
			}
			color := neutralColor
			switch step {
			case "start", "from":
				color = lipgloss.Color("39")
			case "do":
				color = lipgloss.Color("141")
			case "done", "result", "tell", "report", "unchanged":
				color = lipgloss.Color("42")
			case "skip", "keep", "ignore":
				color = lipgloss.Color("214")
			case "discard", "discarded":
				color = lipgloss.Color("75")
			}

			if isError {
				color = lipgloss.Color("9")
			}

			s := stepStyle.Foreground(color).Render("[" + step + "]")

			dataStyle := fileRenderer.NewStyle().Foreground(lipgloss.Color("67"))
			textStyle := fileRenderer.NewStyle().Foreground(lipgloss.Color("252"))
			dimStyle := fileRenderer.NewStyle().Foreground(lipgloss.Color("243"))

			var renderedDetail string
			if isError {
				renderedDetail = fileRenderer.NewStyle().Foreground(lipgloss.Color("9")).Render(details)
			} else if step == "tell" && !strings.HasPrefix(details, "→ minion") && !strings.Contains(details, ":") {
				parts := strings.SplitN(details, "→ ", 2)
				if len(parts) == 2 {
					renderedDetail = dimStyle.Render(parts[0]+"→ ") + textStyle.Render(parts[1])
				}
			}

			if renderedDetail == "" {
				var buf strings.Builder
				lastEnd := 0
				for _, loc := range btRe.FindAllStringIndex(details, -1) {
					before := details[lastEnd:loc[0]]
					for _, urlLoc := range urlRe.FindAllStringIndex(before, -1) {
						buf.WriteString(textStyle.Render(before[:urlLoc[0]]))
						buf.WriteString(dataStyle.Render(before[urlLoc[0]:urlLoc[1]]))
						before = before[urlLoc[1]:]
					}
					buf.WriteString(textStyle.Render(before))
					buf.WriteString(dataStyle.Render(details[loc[0]+1 : loc[1]-1]))
					lastEnd = loc[1]
				}
				remaining := details[lastEnd:]
				for _, urlLoc := range urlRe.FindAllStringIndex(remaining, -1) {
					buf.WriteString(textStyle.Render(remaining[:urlLoc[0]]))
					buf.WriteString(dataStyle.Render(remaining[urlLoc[0]:urlLoc[1]]))
					remaining = remaining[urlLoc[1]:]
				}
				buf.WriteString(textStyle.Render(remaining))
				renderedDetail = buf.String()
			}

			fmt.Fprintf(minionLogFile, "%s %s\n", s, renderedDetail)

			if isError {
				logMessage("ERROR", m.Name, fmt.Sprintf("%s: %s", step, details))
			}
		},
	}

	hasChain, _ := dbStore.HasChainData(m.Filename)
	var runErr error
	if hasChain || triggerType == "chain" {
		runErr = engine.ProcessChainTrigger(runCtxTimeout, m, runCtx)
	} else {
		runErr = engine.RunMission(runCtxTimeout, m, runCtx)
	}

	if runCtx.Stats != nil && character.Enabled() {
		_ = dbStore.UpdateCharacterState(m.Filename, runCtx.Stats.Results, runCtx.Stats.Errors)
	}

	if runErr != nil {
		logMessage("ERROR", m.Name, fmt.Sprintf("Failed: %v", runErr))
	} else {
		statsMsg := fmt.Sprintf("Finished in %s (Fetched: %d, Unchanged: %d, Analyzed: %d, Discarded: %d, Skipped: %d, Results: %d, Sent: %d, Errors: %d)",
			runCtx.Stats.Duration().Round(time.Millisecond*100),
			runCtx.Stats.Fetched,
			runCtx.Stats.Unchanged,
			runCtx.Stats.Analyzed,
			runCtx.Stats.Discarded,
			runCtx.Stats.Skipped,
			runCtx.Stats.Results,
			runCtx.Stats.Sent,
			runCtx.Stats.Errors,
		)
		logMessage("INFO", m.Name, statsMsg)

		fmt.Fprintln(minionLogFile)
		boxStyle := fileRenderer.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("39")).
			Padding(1, 4)
		fmt.Fprintln(minionLogFile, boxStyle.Render(runCtx.Stats.GenerateReport(m.Name)))
		fmt.Fprintln(minionLogFile)
	}
}

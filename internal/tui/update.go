package tui

import (
	"bufio"
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/joho/godotenv"

	"minion/internal/config"
	"minion/internal/store"
)

type logMsg string
type reloadMsg struct{}
type tickActiveJobsMsg struct{}

func tickActiveJobs() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg {
		return tickActiveJobsMsg{}
	})
}

var logChan chan string

// reconcileBeforeTransition enforces the same truth rule the CLI reconciling
// hook enforces — a dead scheduler cannot leave Up rows behind — right
// before the TUI flips a flag and spawns a daemon. A TUI that stayed open
// across a crash must not resurrect stale schedules when it legitimizes a
// new boot. It must run INSIDE the scheduler lock (the caller holds it),
// so a concurrent CLI activation is fenced against this repair.
func (m *model) reconcileBeforeTransition() bool {
	if m.db == nil {
		return true
	}
	if config.VerifiedDeadState() != config.DaemonProbeConfirmedDead {
		return true
	}
	// Orphan cleanup must be CHECKED, not assumed: an undeletable
	// active_jobs row (a rejected DELETE) leaves the screen showing
	// "Running" for a job no daemon will ever finish — a repair failure
	// that must abort the toggle, not silently accompany a fresh boot.
	if err := m.db.ClearActiveJobs(); err != nil {
		m.userNotice(fmt.Sprintf("Scheduler repair failed: orphaned running jobs could not be cleared (%v); nothing was started.", err))
		return false
	}
	active, err := m.db.GetActiveMinions()
	if err != nil {
		m.userNotice("Scheduler repair failed: could not read schedule state; nothing was started.")
		return false
	}
	for filename, isActive := range active {
		if !isActive {
			continue
		}
		if err := m.db.SetMinionStatus(filename, false); err != nil {
			// Fallback: delete the row — absence means Down, so the
			// stale schedule cannot be resurrected by the daemon booted
			// below. Only an undeletable row dooms the repair.
			if derr := m.db.ClearMinionStatus(filename); derr != nil {
				m.userNotice("Scheduler repair failed: a stale schedule could not be reverted; nothing was started.")
				return false
			}
		}
	}
	return true
}

// userNotice surfaces a declination or rollback in the log viewport the
// same way daemon log lines arrive (logMsg's Update path), AND stores it
// as the footer notice so it is visible on every screen — a decline must
// never be invisible just because the operator is on the detail view.
func (m *model) userNotice(text string) {
	m.notice = text
	m.logContent += text + "\n"
	m.logViewport.SetContent(m.logContent)
	m.logViewport.GotoBottom()
}

// lockedTransition runs fn while holding the scheduler lock, so the TUI
// toggle and the CLI use the same serialized reconcile-and-change window.
// It retries a bounded few seconds for interactive comfort; if the lock
// stays busy (a CLI boot window), nothing is changed and false is
// returned — uncertainty preserves existing schedules.
func (m *model) lockedTransition(fn func()) bool {
	var unlock func()
	deadline := time.Now().Add(5 * time.Second)
	for {
		u, acquired, err := config.TryLockScheduler()
		if err == nil && acquired {
			unlock = u
			break
		}
		if err != nil {
			// Coordination impossible: refuse destructive changes.
			m.userNotice("Scheduler lock unavailable; toggle declined.")
			return false
		}
		if time.Now().After(deadline) {
			m.userNotice("Scheduler busy (a CLI activation is in progress); toggle declined.")
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer unlock()
	fn()
	return true
}

// exitCodeOf classifies a c.Run() error into the child's numeric exit code
// (-2 = never ran).
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		code := ee.ExitCode()
		if code < 0 {
			return 1 // signaled / killed
		}
		return code
	}
	return -2
}

// waitOutDeclaredShutdown blocks (bounded) while a daemon that has
// declared shutdown still holds the lifetime lock. Runs WITHOUT the
// scheduler fence: a drain may need locks its exit path acquires.
func waitOutDeclaredShutdown() {
	if !config.DaemonDying() {
		return
	}
	deadline := time.Now().Add(45 * time.Second)
	for config.DaemonLockHeld() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
}

// tuiEnsureScheduler guarantees (or honestly fails) a serving scheduler,
// using FRESH liveness under the held lock — never the cached flag. The
// spawned `run -d` carries explicit outcome semantics (0 = boot, 3 =
// adopted by a proven owner, anything else = failure).
func (m *model) tuiEnsureScheduler() bool {
	if config.DaemonOwnerProven() && !config.DaemonDying() {
		m.daemonRunning = true
		return true
	}
	// A declared shutdown means the master will never tick again, and a
	// boot beside it (transition child adopting it) strands the intent.
	// This runs INSIDE the scheduler fence — never wait here: the caller
	// waited outside, and a still-dying owner is an honest decline that
	// the caller may retry (reviewer: waiting while holding the fence,
	// then booting without a post-drain recheck, revives stale rows).
	if config.DaemonDying() {
		m.userNotice("The scheduler is shutting down; the action was declined. Retry once it exits.")
		m.daemonRunning = false
		return false
	}
	// An existing but UNVERIFIABLE pid record (garbage, a legacy daemon
	// that holds no lifetime lock) cannot be checked — and booting beside
	// it creates a second master with no coordination. Refuse, with the
	// operator instruction to clear it deliberately.
	if config.PIDFilePresent() && config.ProbeDaemonState() != config.DaemonProbeConfirmedDead && !config.DaemonOwnerProven() {
		m.userNotice("The scheduler PID record is present but unverifiable; refusing to start a second scheduler. Remove the stale record if you are certain no scheduler is running.")
		m.daemonRunning = false
		return false
	}
	c := exec.Command(os.Args[0], "run", "-d")
	c.Env = append(os.Environ(), "MINION_TRANSITION=1")
	code := exitCodeOf(c.Run())
	if code == 0 || code == 3 {
		m.daemonRunning = true
		return true
	}
	m.daemonRunning = false
	if code > 0 {
		m.userNotice(fmt.Sprintf("Scheduler daemon failed to start (exit %d); nothing was scheduled.", code))
	} else {
		m.userNotice("Scheduler daemon failed to start; nothing was scheduled.")
	}
	return false
}

// tuiToggle flips one minion's schedule flag under the scheduler lock with
// the same reconcile-and-boot rules the CLI uses; on a failed boot the flip
// is rolled back so a false Up never survives.
func (m *model) tuiToggle(filename string) {
	m.notice = ""
	stopDaemon := false
	retireRecord := ""
	var currentState bool
	needEnsure := false
	m.lockedTransition(func() {
		if !m.reconcileBeforeTransition() {
			return
		}
		currentState = m.db.GetMinionStatus(filename)
		newState := !currentState
		if err := m.db.SetMinionStatus(filename, newState); err != nil {
			// A silent failed write would leave the screen claiming a
			// state the database never accepted. Say it.
			m.userNotice("Toggle failed: could not save the new state; nothing changed.")
			return
		}
		if newState {
			needEnsure = true
			return
		}
		m.upCount--
		// A retirement is only a candidate here: the helper re-reads
		// DB truth under the scheduler lock before signaling, so work
		// or schedules accepted after this decision keep the daemon
		// alive. The record is captured NOW (decision time), not
		// after the lock drops: retirement must address the daemon
		// this decision was about, never one booted in between.
		if b, rerr := os.ReadFile(config.PIDPath); rerr == nil {
			retireRecord = strings.TrimSpace(string(b))
		}
		stopDaemon = true
	})

	if needEnsure {
		// The activation phase is its own decision, taken AFTER any
		// shutdown that was declared while the write was pending has
		// drained: wait OUTSIDE the fence (holding it would block the
		// very exit), then reacquire, RE-READ the world, reconcile the
		// dead generation's rows away, re-assert only this toggle, and
		// only then boot. Reviewer: the earlier single-phase version
		// booted exempt from its own repair and revived `second`.
		activated := false
		for attempt := 0; attempt < 3 && !activated; attempt++ {
			waitOutDeclaredShutdown()
			retrying := false
			m.lockedTransition(func() {
				// Death first: a historical shutting-down ack must never
				// veto the next activation (reviewer: the last schedule
				// could not be turned back on).
				if config.VerifiedDeadState() == config.DaemonProbeConfirmedDead {
					if !m.reconcileBeforeTransition() {
						if rerr := m.db.SetMinionStatus(filename, currentState); rerr != nil {
							m.userNotice(fmt.Sprintf("Toggle failed AND the rollback could not record the previous state (%v); this schedule may still show Up — run `minion list` to repair.", rerr))
						} else {
							m.userNotice("Toggle reverted: the scheduler did not start.")
						}
						activated = true
						return
					}
					// reconcile flipped every stale row (this one included)
					if err := m.db.SetMinionStatus(filename, true); err != nil {
						m.userNotice("Toggle failed: could not save the new state; nothing changed.")
						activated = true
						return
					}
				}
				if config.DaemonDying() {
					retrying = true // a live generation is still draining; wait outside and retry
					return
				}
				m.upCount++
				if !m.tuiEnsureScheduler() {
					m.upCount--
					if rerr := m.db.SetMinionStatus(filename, currentState); rerr != nil {
						m.userNotice(fmt.Sprintf("Toggle failed AND the rollback could not record the previous state (%v); this schedule may still show Up — run `minion list` to repair.", rerr))
					} else {
						m.userNotice("Toggle reverted: the scheduler did not start.")
					}
				}
				activated = true
			})
			if retrying && attempt == 2 {
				if rerr := m.db.SetMinionStatus(filename, currentState); rerr != nil {
					m.userNotice(fmt.Sprintf("Toggle failed AND the rollback could not record the previous state (%v); this schedule may still show Up — run `minion list` to repair.", rerr))
				} else {
					m.userNotice("Toggle reverted: the scheduler did not start.")
				}
			}
		}
	}

	// The helper runs OUTSIDE the locked window: it takes the scheduler
	// lock itself for its final decision (activation serialization), then
	// signals and waits for exit without holding any lock the daemon's
	// own shutdown could need.
	if stopDaemon {
		// The helper always runs: with an empty record it refuses to
		// signal anything (`down` rejects missing targets rather than
		// falling through to an unrestricted kill), while a valid one
		// lets it re-check schedules/work under the scheduler lock.
		c := exec.Command(os.Args[0], "down", "--pid-target", retireRecord)
		_ = c.Run()
		if retireRecord != "" {
			m.daemonRunning = false
		}
	}
}

// tuiQueueRun queues a one-shot run and ensures an executor exists using
// fresh liveness; a failed spawn is surfaced in the log viewport instead of
// silently stranding the queued run. The DB — not the model's cached
// activeJobs — decides whether the minion is already running: that cache
// keeps claiming "running" for a job whose daemon died, and trusting it
// strands exactly the crashed jobs this operation must resume.
func (m *model) tuiQueueRun(filename string) {
	m.notice = ""
	queued := false
	m.lockedTransition(func() {
		if !m.reconcileBeforeTransition() {
			return
		}
		if active, err := m.db.GetActiveJobs(); err == nil && active[filename] {
			m.userNotice("Run declined: the minion is already running.")
			return
		}
		if err := m.db.QueueRun(filename); err != nil {
			m.userNotice("Run failed: the queue write was rejected; nothing was scheduled.")
			return
		}
		queued = true
	})
	if queued {
		// Same two-phase discipline as the toggle: the executor decision
		// is taken only after any shutdown declared during the write has
		// drained, under a freshly reacquired fence, with a re-read and
		// reconcile immediately before the boot. The queued row itself
		// survives reconcile (it never touches run_queue).
		done := false
		for attempt := 0; attempt < 3 && !done; attempt++ {
			waitOutDeclaredShutdown()
			m.lockedTransition(func() {
				if config.DaemonDying() {
					return // loop re-waits outside the fence
				}
				if config.VerifiedDeadState() == config.DaemonProbeConfirmedDead {
					if !m.reconcileBeforeTransition() {
						m.userNotice("The run stays queued; the scheduler repair failed and nothing was started.")
						done = true
						return
					}
				}
				if !m.tuiEnsureScheduler() {
					m.userNotice("The run stays queued and will execute on the next successful scheduler start.")
				}
				done = true
			})
		}
	}
	go ensureQueuedRunExecutes(filename)
}

// ensureQueuedRunExecutes closes the activation race the locked window
// cannot see: the queue write may land while the current daemon is
// already dying (a shutdown in flight still counts as a proven owner
// for a few milliseconds). Poll briefly on a detached goroutine; if the
// run is still queued and nobody proves ownership, boot a scheduler
// for it. The UI never blocks on this.
func ensureQueuedRunExecutes(filename string) {
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(300 * time.Millisecond)
		dbStore, err := store.InitStore(config.DBPath)
		if err != nil {
			return
		}
		queued, qerr := dbStore.GetRunQueue()
		dbStore.Close()
		if qerr != nil {
			return
		}
		still := false
		for _, f := range queued {
			if f == filename {
				still = true
				break
			}
		}
		if !still {
			return
		}
		if !config.DaemonOwnerProven() {
			c := exec.Command(os.Args[0], "run", "-d")
			_ = c.Run()
			return
		}
	}
}

func listenForLogs(c chan string) tea.Cmd {
	return func() tea.Msg {
		if c == nil {
			return nil
		}
		msg, ok := <-c
		if !ok {
			return nil
		}
		return logMsg(msg)
	}
}

func (m *model) syncBuilderViewport() {
	w := m.width - 4
	if w < 10 {
		w = 10
	}

	_, contentH := contentHeight(m.mainH)
	if contentH < 3 {
		contentH = 3
	}
	m.builderViewport.Width = w
	m.builderViewport.Height = contentH

	if m.state == stateForm {
		isEditMode := true
		content := m.renderBuilderString(w, contentH, isEditMode)
		lines := strings.Split(content, "\n")

		cursorLine := -1
		for i, l := range lines {
			if strings.HasPrefix(l, "> ") || strings.Contains(l, "> ") || strings.Contains(l, "┃ ") || strings.Contains(l, "Step type") {
				cursorLine = i
				break
			}
		}

		m.builderViewport.SetContent(content)

		if cursorLine != -1 {
			if cursorLine < m.builderViewport.YOffset {
				m.builderViewport.SetYOffset(cursorLine)
			} else if cursorLine+10 >= m.builderViewport.YOffset+m.builderViewport.Height {
				m.builderViewport.SetYOffset(cursorLine + 10 - m.builderViewport.Height + 1)
			}
		}
	} else if m.state == stateDetail {
		content := m.renderBuilderString(w, contentH, false)
		m.builderViewport.SetContent(content)
	}
}

func (m *model) updateListOffset() {
	_, contentH := contentHeight(m.mainH)
	avail := contentH - 2
	if avail < 1 {
		avail = 1
	}
	if m.cursor < m.listOffset {
		m.listOffset = m.cursor
	} else if m.cursor >= m.listOffset+avail {
		m.listOffset = m.cursor - avail + 1
	}
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	var cmd tea.Cmd

	if m.state == stateForm {
		if m.confirmDelete {
			if keyMsg, ok := msg.(tea.KeyMsg); ok {
				if keyMsg.String() == "y" || keyMsg.String() == "Y" {
					row := m.builderRows[m.builderCursor]
					isStepDelete := row.Type == rowStepHeader || row.Type == rowDeleteStep
					if isStepDelete {
						steps := m.builderData.Steps
						m.builderData.Steps = append(steps[:row.StepIndex], steps[row.StepIndex+1:]...)
					} else if (row.Type == rowStepField || row.Type == rowRemoveSubItem) && row.TargetIndex != -1 {
						step := m.builderData.Steps[row.StepIndex]
						step.RemoveArrayItem(row.Field, row.TargetIndex)
					}
					m.refreshBuilderRows()
					if isStepDelete {
						deletedIdx := row.StepIndex
						if len(m.builderData.Steps) > deletedIdx {
							for i, r := range m.builderRows {
								if r.Type == rowStepHeader && r.StepIndex == deletedIdx {
									m.builderCursor = i
									break
								}
							}
						} else if len(m.builderData.Steps) > 0 {
							prevIdx := len(m.builderData.Steps) - 1
							for i, r := range m.builderRows {
								if r.Type == rowAddStep && r.StepIndex == prevIdx {
									m.builderCursor = i
									break
								}
							}
						} else if m.builderCursor >= len(m.builderRows) {
							m.builderCursor = len(m.builderRows) - 1
						}
					} else {
						if m.builderCursor >= len(m.builderRows) {
							m.builderCursor = len(m.builderRows) - 1
						}
					}
				}
				m.confirmDelete = false
				m.syncBuilderViewport()
				return m, tea.Batch(cmds...)
			}
		}

		if m.editMode {
			row := m.builderRows[m.builderCursor]

			if m.addStepMode {
				if keyMsg, ok := msg.(tea.KeyMsg); ok && key.Matches(keyMsg, key.NewBinding(key.WithKeys("tab"))) {
					sugs, _ := getSuggestions(true, "", "", m.textInput.Value())
					if len(sugs) > 0 {
						m.textInput.SetValue(sugs[0])
						m.textInput.SetCursor(len(sugs[0]))
					}
					m.syncBuilderViewport()
					return m, tea.Batch(cmds...)
				}

				var tiCmd tea.Cmd
				m.textInput, tiCmd = m.textInput.Update(msg)
				cmds = append(cmds, tiCmd)

				if keyMsg, ok := msg.(tea.KeyMsg); ok {
					if key.Matches(keyMsg, key.NewBinding(key.WithKeys("enter"))) {
						val := strings.ToLower(strings.TrimSpace(m.textInput.Value()))

						// Auto-select top suggestion if the input isn't exact
						sugs, isStrict := getSuggestions(true, "", "", val)
						if len(sugs) > 0 && isStrict {
							isExact := false
							for _, s := range sugs {
								if s == val {
									isExact = true
									break
								}
							}
							if !isExact {
								val = sugs[0]
							}
						}

						var newStep Step
						switch val {
						case "when":
							newStep = &WhenStep{}
						case "from":
							newStep = &FromStep{Sources: []config.Source{{}}}
						case "keep":
							newStep = &KeepStep{}
						case "ignore":
							newStep = &IgnoreStep{}
						case "do":
							newStep = &DoStep{}
						case "tell":
							newStep = &TellStep{}
						case "report":
							newStep = &ReportStep{}
						case "settings":
							newStep = &SettingsStep{Settings: config.Settings{Timeout: 15, Delay: 2}}
						}

						if newStep != nil {
							insertIdx := m.builderRows[m.builderCursor].StepIndex + 1
							if m.builderRows[m.builderCursor].StepIndex == -2 {
								insertIdx = 0
							}
							m.builderData.Steps = append(m.builderData.Steps[:insertIdx],
								append([]Step{newStep}, m.builderData.Steps[insertIdx:]...)...)
							m.refreshBuilderRows()

							m.editMode = false
							m.addStepMode = false
							m.textInput.Blur()

							targetStepIndex := insertIdx
							focused := false

							// Try rowStepField first
							for i, r := range m.builderRows {
								if r.Type == rowStepField && r.StepIndex == targetStepIndex {
									m.builderCursor = i
									if r.Field == "DoTask" {
										m.editMode = true
										m.textArea.SetValue(r.Value)
										m.textArea.Focus()
										cmds = append(cmds, textarea.Blink)
									} else {
										m.editMode = true
										m.textInput.Reset()
										m.textInput.Prompt = "> "
										m.textInput.SetValue(r.Value)
										m.textInput.Focus()
										cmds = append(cmds, textinput.Blink)
									}
									focused = true
									break
								}
							}
							if !focused {
								// Fallback to rowStepHeader (When, Do, Keep, Ignore)
								for i, r := range m.builderRows {
									if r.Type == rowStepHeader && r.StepIndex == targetStepIndex && r.Field != "" {
										m.builderCursor = i
										if r.Field == "DoTask" {
											m.editMode = true
											m.textArea.SetValue(r.Value)
											m.textArea.Focus()
											cmds = append(cmds, textarea.Blink)
										} else if r.Field == "KeepWords" || r.Field == "IgnoreWords" {
											m.editMode = true
											m.textInput.Reset()
											m.textInput.Prompt = "(comma separated)> "
											m.textInput.SetValue(r.Value)
											m.textInput.Focus()
											cmds = append(cmds, textinput.Blink)
										} else {
											m.editMode = true
											m.textInput.Reset()
											m.textInput.Prompt = "> "
											m.textInput.SetValue(r.Value)
											m.textInput.Focus()
											cmds = append(cmds, textinput.Blink)
										}
										focused = true
										break
									}
								}
							}
							if !focused {
								// Fallback to add sub-item button (Tell, Report with no targets)
								for i, r := range m.builderRows {
									if r.Type == rowAddSubItem && r.StepIndex == targetStepIndex {
										m.builderCursor = i
										focused = true
										break
									}
								}
							}
						} else {
							m.editMode = false
							m.addStepMode = false
							m.textInput.Blur()
						}
					} else if keyMsg.Type == tea.KeyEsc {
						m.editMode = false
						m.addStepMode = false
						m.textInput.Blur()
					}
				}
				m.syncBuilderViewport()
				return m, tea.Batch(cmds...)
			}

			if m.addSubItemField != "" {
				if keyMsg, ok := msg.(tea.KeyMsg); ok && key.Matches(keyMsg, key.NewBinding(key.WithKeys("tab"))) {
					var allSugs []string
					if m.addSubItemField == "From" {
						allSugs = []string{"url", "search", "minion", "command", "file"}
					} else {
						allSugs = []string{"ntfy", "discord", "http_request", "minion", "file"}
					}
					input := strings.ToLower(strings.TrimSpace(m.textInput.Value()))
					var sugs []string
					for _, s := range allSugs {
						if strings.HasPrefix(s, input) {
							sugs = append(sugs, s)
						}
					}
					if len(sugs) > 0 {
						m.textInput.SetValue(sugs[0])
						m.textInput.SetCursor(len(sugs[0]))
					}
					m.syncBuilderViewport()
					return m, tea.Batch(cmds...)
				}

				var tiCmd tea.Cmd
				m.textInput, tiCmd = m.textInput.Update(msg)
				cmds = append(cmds, tiCmd)

				if keyMsg, ok := msg.(tea.KeyMsg); ok {
					if key.Matches(keyMsg, key.NewBinding(key.WithKeys("enter"))) {
						val := strings.ToLower(strings.TrimSpace(m.textInput.Value()))

						var allSugs []string
						if m.addSubItemField == "From" {
							allSugs = []string{"url", "search", "minion", "command", "file"}
						} else {
							allSugs = []string{"ntfy", "discord", "http_request", "minion", "file"}
						}
						matched := ""
						for _, s := range allSugs {
							if s == val {
								matched = s
								break
							}
							if matched == "" && strings.HasPrefix(s, val) {
								matched = s
							}
						}
						if matched == "" {
							m.syncBuilderViewport()
							return m, tea.Batch(cmds...)
						}
						val = matched

						if m.addSubItemField == "From" {
							step := m.builderData.Steps[m.addSubItemIdx]
							switch val {
							case "url":
								step.AddArrayItem("FromURL")
							case "search":
								step.AddArrayItem("FromSearch")
							case "command":
								step.AddArrayItem("FromCommand")
							case "file":
								step.AddArrayItem("FromFile")
							default:
								step.AddArrayItem("FromMinion")
							}
							fromStep := m.builderData.Steps[m.addSubItemIdx].(*FromStep)
							m.refreshBuilderRows()

							newTargetIdx := len(fromStep.Sources) - 1
							for i, r := range m.builderRows {
								if r.StepIndex == m.addSubItemIdx && r.TargetIndex == newTargetIdx && r.Type == rowStepField {
									m.builderCursor = i
									m.editMode = true
									m.textInput.Reset()
									m.textInput.Prompt = "> "
									m.textInput.SetValue(r.Value)
									m.textInput.Focus()
									cmds = append(cmds, textinput.Blink)
									break
								}
							}
						} else {
							step := m.builderData.Steps[m.addSubItemIdx]
							step.AddArrayItem(m.addSubItemField)
							var newTargetIdx int
							if tellStep, ok := step.(*TellStep); ok {
								newTargetIdx = len(tellStep.Targets) - 1
								tellStep.Targets[newTargetIdx][val] = ""
							} else if reportStep, ok := step.(*ReportStep); ok {
								newTargetIdx = len(reportStep.Targets) - 1
								reportStep.Targets[newTargetIdx][val] = ""
							}
							m.refreshBuilderRows()

							for i, r := range m.builderRows {
								if r.StepIndex == m.addSubItemIdx && r.TargetIndex == newTargetIdx && r.Type == rowStepField {
									m.builderCursor = i
									m.editMode = true
									m.textInput.Reset()
									m.textInput.Prompt = "> "
									m.textInput.SetValue(r.Value)
									m.textInput.Focus()
									cmds = append(cmds, textinput.Blink)
									break
								}
							}
						}
						m.addSubItemField = ""
						m.addSubItemIdx = 0
						m.syncBuilderViewport()
						return m, tea.Batch(cmds...)
					} else if keyMsg.Type == tea.KeyEsc {
						m.editMode = false
						m.addSubItemField = ""
						m.addSubItemIdx = 0
						m.textInput.Blur()
					}
					m.syncBuilderViewport()
					return m, tea.Batch(cmds...)
				}
			}
			if row.Type == rowStepHeader && row.Field != "" {
				if keyMsg, ok := msg.(tea.KeyMsg); ok && key.Matches(keyMsg, key.NewBinding(key.WithKeys("tab"))) {
					if row.Field == "When" {
						sugs, _ := getSuggestions(false, "When", "", m.textInput.Value())
						if len(sugs) > 0 {
							m.textInput.SetValue(sugs[0])
							m.textInput.SetCursor(len(sugs[0]))
						}
						m.syncBuilderViewport()
						return m, tea.Batch(cmds...)
					}
				}
				if row.Field == "DoTask" {
					var taCmd tea.Cmd
					m.textArea, taCmd = m.textArea.Update(msg)
					cmds = append(cmds, taCmd)
					if keyMsg, ok := msg.(tea.KeyMsg); ok {
						if keyMsg.Type == tea.KeyEsc {
							val := m.textArea.Value()
							step := m.builderData.Steps[row.StepIndex]
							_ = step.UpdateField(row.Field, row.TargetIndex, val)
							m.refreshBuilderRows()
							m.editMode = false
							m.textArea.Blur()
							m.syncBuilderViewport()
							return m, tea.Batch(cmds...)
						}
					}
				} else {
					var tiCmd tea.Cmd
					m.textInput, tiCmd = m.textInput.Update(msg)
					cmds = append(cmds, tiCmd)
					if keyMsg, ok := msg.(tea.KeyMsg); ok {
						if key.Matches(keyMsg, key.NewBinding(key.WithKeys("enter"))) {
							val := m.textInput.Value()
							step := m.builderData.Steps[row.StepIndex]
							_ = step.UpdateField(row.Field, row.TargetIndex, val)
							m.refreshBuilderRows()
							m.editMode = false
							m.textInput.Blur()
							m.syncBuilderViewport()
							return m, tea.Batch(cmds...)
						} else if keyMsg.Type == tea.KeyEsc {
							m.editMode = false
							m.textInput.Blur()
						}
					}
				}
				m.syncBuilderViewport()
				return m, tea.Batch(cmds...)
			}

			if row.Field == "DoTask" || row.Field == "DeliverPayload" || row.Field == "ReportPayload" {
				var taCmd tea.Cmd
				m.textArea, taCmd = m.textArea.Update(msg)
				cmds = append(cmds, taCmd)

				if keyMsg, ok := msg.(tea.KeyMsg); ok {
					if keyMsg.Type == tea.KeyEsc {
						step := m.builderData.Steps[row.StepIndex]
						_ = step.UpdateField(row.Field, row.TargetIndex, m.textArea.Value())
						m.refreshBuilderRows()
						m.editMode = false
						m.textArea.Blur()
					}
				}
			} else {
				contextType := func() string {
					if (row.Field == "TellURL" || row.Field == "ReportURL") && row.StepIndex >= 0 && row.StepIndex < len(m.builderData.Steps) && row.TargetIndex >= 0 {
						if tellStep, ok := m.builderData.Steps[row.StepIndex].(*TellStep); ok {
							if row.TargetIndex < len(tellStep.Targets) {
								for k := range tellStep.Targets[row.TargetIndex] {
									if k == "ntfy" || k == "discord" || k == "http_request" || k == "minion" || k == "file" {
										return k
									}
								}
							}
						}
						if reportStep, ok := m.builderData.Steps[row.StepIndex].(*ReportStep); ok {
							if row.TargetIndex < len(reportStep.Targets) {
								for k := range reportStep.Targets[row.TargetIndex] {
									if k == "ntfy" || k == "discord" || k == "http_request" || k == "minion" || k == "file" {
										return k
									}
								}
							}
						}
					}
					return ""
				}()

				if keyMsg, ok := msg.(tea.KeyMsg); ok && key.Matches(keyMsg, key.NewBinding(key.WithKeys("tab"))) {
					sugs, _ := getSuggestions(false, row.Field, contextType, m.textInput.Value())
					if len(sugs) > 0 {
						m.sugHighlight++
						if m.sugHighlight >= len(sugs) {
							m.sugHighlight = 0
						}
					}
					m.syncBuilderViewport()
					return m, tea.Batch(cmds...)
				}

				var tiCmd tea.Cmd
				prevVal := m.textInput.Value()
				m.textInput, tiCmd = m.textInput.Update(msg)
				cmds = append(cmds, tiCmd)
				if m.textInput.Value() != prevVal {
					m.sugHighlight = -1
				}

				if keyMsg, ok := msg.(tea.KeyMsg); ok {
					if key.Matches(keyMsg, key.NewBinding(key.WithKeys("enter"))) {
						val := m.textInput.Value()

						sugs, isStrict := getSuggestions(false, row.Field, contextType, val)
						if len(sugs) > 0 && m.sugHighlight >= 0 && m.sugHighlight < len(sugs) {
							val = sugs[m.sugHighlight]
							m.sugHighlight = -1
							m.textInput.SetValue(val)
							m.textInput.SetCursor(len(val))
						} else if len(sugs) > 0 && isStrict {
							isExact := false
							for _, s := range sugs {
								if s == val {
									isExact = true
									break
								}
							}
							if !isExact {
								val = sugs[0]
							}
						}
						if len(sugs) == 1 && val != sugs[0] {
							val = sugs[0]
							m.sugHighlight = -1
							if row.StepIndex >= 0 {
								step := m.builderData.Steps[row.StepIndex]
								_ = step.UpdateField(row.Field, row.TargetIndex, val)
							}
							m.textInput.SetValue(val)
							m.textInput.SetCursor(len(val))
							m.refreshBuilderRows()
							m.syncBuilderViewport()
							return m, tea.Batch(cmds...)
						}

						if row.StepIndex == -1 {
							if row.Field == "Name" {
								m.builderData.Name = val
							}
						} else {
							step := m.builderData.Steps[row.StepIndex]
							_ = step.UpdateField(row.Field, row.TargetIndex, val)
						}
						m.refreshBuilderRows()

						// Auto-jump to the next editable field within the same step
						m.editMode = false
						m.textInput.Blur()
						if row.StepIndex != -1 {
							for i := m.builderCursor + 1; i < len(m.builderRows); i++ {
								nextRow := m.builderRows[i]
								if nextRow.StepIndex == row.StepIndex && (nextRow.Type == rowStepField || nextRow.Type == rowAddSubItem || nextRow.Type == rowRemoveSubItem) && nextRow.Field != "BrowseRender" {
									m.builderCursor = i

									if nextRow.Type == rowAddSubItem || nextRow.Type == rowRemoveSubItem {
										// just highlight the button, don't enter edit mode
										break
									}

									m.editMode = true
									m.textInput.Reset()
									m.textInput.Prompt = "> "
									m.textInput.SetValue(nextRow.Value)
									m.textInput.Focus()
									cmds = append(cmds, textinput.Blink)
									break
								}
							}
						}
					} else if keyMsg.Type == tea.KeyEsc {
						m.editMode = false
						m.textInput.Blur()
					}
				}
			}
			m.syncBuilderViewport()
			return m, tea.Batch(cmds...)
		} else {
			if keyMsg, ok := msg.(tea.KeyMsg); ok {
				switch {
				case key.Matches(keyMsg, m.keys.Quit):
					return m, tea.Quit
				case key.Matches(keyMsg, m.keys.Back):
					if m.builderData != nil && m.builderData.IsNew {
						m.state = stateDashboard
						m.loadState()
					} else {
						m.state = stateDetail
						m.builderViewport.SetYOffset(0)
					}
					m.syncBuilderViewport()
					return m, nil
				case key.Matches(keyMsg, m.keys.Up):
					if m.builderCursor > 0 {
						m.builderCursor--
						for m.builderCursor > 0 && m.builderRows[m.builderCursor].Type == rowSpacer {
							m.builderCursor--
						}
					}
				case key.Matches(keyMsg, m.keys.Down):
					if m.builderCursor < len(m.builderRows)-1 {
						m.builderCursor++
						for m.builderCursor < len(m.builderRows)-1 && m.builderRows[m.builderCursor].Type == rowSpacer {
							m.builderCursor++
						}
					}
				case keyMsg.String() == "J" || keyMsg.String() == "shift+down":
					row := m.builderRows[m.builderCursor]
					if row.Type == rowStepHeader && row.StepIndex < len(m.builderData.Steps)-1 {
						m.builderData.Steps[row.StepIndex], m.builderData.Steps[row.StepIndex+1] = m.builderData.Steps[row.StepIndex+1], m.builderData.Steps[row.StepIndex]
						m.refreshBuilderRows()
						// adjust cursor to follow
						for i, r := range m.builderRows {
							if r.Type == rowStepHeader && r.StepIndex == row.StepIndex+1 {
								m.builderCursor = i
								break
							}
						}
					}
				case keyMsg.String() == "K" || keyMsg.String() == "shift+up":
					row := m.builderRows[m.builderCursor]
					if row.Type == rowStepHeader && row.StepIndex > 0 {
						m.builderData.Steps[row.StepIndex], m.builderData.Steps[row.StepIndex-1] = m.builderData.Steps[row.StepIndex-1], m.builderData.Steps[row.StepIndex]
						m.refreshBuilderRows()
						for i, r := range m.builderRows {
							if r.Type == rowStepHeader && r.StepIndex == row.StepIndex-1 {
								m.builderCursor = i
								break
							}
						}
					}
				case keyMsg.String() == "x" || keyMsg.String() == "delete":
					row := m.builderRows[m.builderCursor]
					if row.Type == rowStepHeader || row.Type == rowDeleteStep || ((row.Type == rowStepField || row.Type == rowRemoveSubItem) && row.TargetIndex != -1) {
						m.confirmDelete = true
					}
				case keyMsg.String() == "a":
					m.builderCursor = len(m.builderRows) - 1 // move cursor to Add Step
					m.addStepMode = true
					m.editMode = true
					m.textInput.Reset()
					m.textInput.Prompt = "Step type: "
					m.textInput.Focus()
					cmds = append(cmds, textinput.Blink)
				case keyMsg.String() == "s":
					_ = saveBuilder(m.builderData)
					m.dirty = false
					m.syncBuilderViewport()
				case keyMsg.String() == "enter" || keyMsg.String() == "e":
					row := m.builderRows[m.builderCursor]

					if row.Type == rowAddStep {
						m.addStepMode = true
						m.editMode = true
						m.textInput.Reset()
						m.textInput.Prompt = "Step type: "
						m.textInput.Focus()
						cmds = append(cmds, textinput.Blink)
					} else if row.Type == rowEnabled {
						m.builderData.Enabled = !m.builderData.Enabled
						m.refreshBuilderRows()
					} else if row.Field == "BrowseRender" {
						step := m.builderData.Steps[row.StepIndex]
						_ = step.UpdateField("BrowseRenderToggle", row.TargetIndex, "")
						m.refreshBuilderRows()
					} else if row.Field == "DeliverMarkdown" {
						step := m.builderData.Steps[row.StepIndex]
						_ = step.UpdateField("DeliverMarkdownToggle", row.TargetIndex, "")
						m.refreshBuilderRows()
					} else if row.Field == "ReportMarkdown" {
						step := m.builderData.Steps[row.StepIndex]
						_ = step.UpdateField("ReportMarkdownToggle", row.TargetIndex, "")
						m.refreshBuilderRows()
					} else if row.Type == rowRemoveSubItem || row.Type == rowDeleteStep {
						m.confirmDelete = true
					} else if row.Type == rowAddSubItem {
						if row.Field == "From" {
							m.addSubItemIdx = row.StepIndex
							m.addSubItemField = "From"
							m.editMode = true
							m.textInput.Reset()
							m.textInput.Prompt = "Source type (url/search/file): "
							m.textInput.Focus()
							cmds = append(cmds, textinput.Blink)
						} else if row.Field == "Tell" || row.Field == "Report" {
							m.addSubItemIdx = row.StepIndex
							m.addSubItemField = row.Field
							m.editMode = true
							m.textInput.Reset()
							m.textInput.Prompt = "Target type (ntfy/discord/http_request/minion/file): "
							m.textInput.Focus()
							cmds = append(cmds, textinput.Blink)
						} else {
							step := m.builderData.Steps[row.StepIndex]
							step.AddArrayItem(row.Field)
							m.refreshBuilderRows()

							m.editMode = false
							m.textInput.Blur()

							if m.builderCursor > 0 {

								targetIndexToFind := -1
								var targetField string

								if row.Field == "BrowseAddTarget" {
									targetField = "BrowseURL"
								} else if row.Field == "SearchAddQuery" {
									targetField = "SearchQuery"
								} else if row.Field == "FilterAddKeep" {
									targetField = "FilterKeep"
								} else if row.Field == "FilterAddDrop" {
									targetField = "FilterDrop"
								}

								if targetField != "" {
									for i := len(m.builderRows) - 1; i >= 0; i-- {
										r := m.builderRows[i]
										if r.StepIndex == row.StepIndex && r.Field == targetField {
											if r.TargetIndex > targetIndexToFind {
												targetIndexToFind = r.TargetIndex
												m.builderCursor = i
											}
										}
									}
								}

								targetRow := m.builderRows[m.builderCursor]
								if targetRow.Type == rowStepField {
									m.editMode = true
									m.textInput.Reset()
									m.textInput.Prompt = "> "
									m.textInput.SetValue(targetRow.Value)
									m.textInput.Focus()
									cmds = append(cmds, textinput.Blink)
								}
							}
						}
					} else if row.Type == rowStepHeader {
						if row.Field != "" {
							if row.Field == "DoTask" {
								m.editMode = true
								m.textArea.SetValue(row.Value)
								m.textArea.Focus()
								cmds = append(cmds, textarea.Blink)
							} else {
								m.editMode = true
								m.textInput.Reset()
								if row.Field == "KeepWords" || row.Field == "IgnoreWords" {
									m.textInput.Prompt = "(comma separated)> "
								} else {
									m.textInput.Prompt = "> "
								}
								m.textInput.SetValue(row.Value)
								m.textInput.Focus()
								cmds = append(cmds, textinput.Blink)
							}
						} else {
							// Hitting enter on a step header: auto-jump to its first field
							for i, r := range m.builderRows {
								if r.Type == rowStepField && r.StepIndex == row.StepIndex {
									m.builderCursor = i
									if r.Field == "DoTask" {
										m.editMode = true
										m.textArea.SetValue(r.Value)
										m.textArea.Focus()
										cmds = append(cmds, textarea.Blink)
									} else {
										m.editMode = true
										m.textInput.Reset()
										m.textInput.Prompt = "> "
										m.textInput.SetValue(r.Value)
										m.textInput.Focus()
										cmds = append(cmds, textinput.Blink)
									}
									break
								}
							}
						}
					} else if row.Type == rowStepField || row.Type == rowName {
						if row.Field == "DoTask" || row.Field == "DeliverPayload" || row.Field == "ReportPayload" {
							m.editMode = true
							m.textArea.SetValue(row.Value)
							m.textArea.Focus()
							cmds = append(cmds, textarea.Blink)
						} else {
							m.editMode = true
							m.textInput.Reset()
							m.textInput.Prompt = "> "
							if row.StepIndex == -1 {
								if row.Field == "Name" {
									m.textInput.SetValue(m.builderData.Name)
								}
							} else {
								m.textInput.SetValue(row.Value)
							}
							m.textInput.Focus()
							cmds = append(cmds, textinput.Blink)
						}
					}
				}
			}

			m.syncBuilderViewport()
			return m, tea.Batch(cmds...)
		}
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.help.Width = msg.Width - 4
		if m.help.Width < 10 {
			m.help.Width = 10
		}

		headerH := lipgloss.Height(m.renderHeader(m.width - 2))
		footerH := lipgloss.Height(m.renderFooter(m.width - 2))
		m.mainH = m.height - headerH - footerH
		if m.mainH < 5 {
			m.mainH = 5
		}

		vpWidth := m.width - 6
		if vpWidth < 10 {
			vpWidth = 10
		}

		vpHeight := m.mainH - 3
		if vpHeight < 5 {
			vpHeight = 5
		}

		m.textArea.SetWidth(vpWidth)
		m.textArea.SetHeight(vpHeight)

		if m.logViewport.Width == 0 {
			m.logViewport = viewport.New(vpWidth, vpHeight)
		} else {
			m.logViewport.Width = vpWidth
			m.logViewport.Height = vpHeight
		}

		if m.state == stateDetail || m.state == stateForm {
			m.syncBuilderViewport()
		}

	case tea.KeyMsg:
		switch {
		case key.Matches(msg, m.keys.Quit):
			return m, tea.Quit

		case key.Matches(msg, m.keys.Back):
			if m.state == stateLogs {
				m.tailing = false
				m.state = stateDashboard
				m.loadState()
				m.syncBuilderViewport()
			}
		}

		if m.state == stateDashboard {
			if m.confirmDelete {
				if msg.String() == "y" || msg.String() == "Y" {
					if len(m.minions) > 0 {
						target := m.minions[m.cursor].Filename
						path := filepath.Join(config.MinionsDir, target)
						_ = os.Remove(path)
						m.loadState()

						if m.cursor >= len(m.minions) {
							m.cursor = len(m.minions) - 1
							if m.cursor < 0 {
								m.cursor = 0
							}
						}
						m.updateListOffset()
					}
				}
				m.confirmDelete = false
				m.syncBuilderViewport()
				return m, tea.Batch(cmds...)
			}

			switch {
			case key.Matches(msg, m.keys.Up):
				if m.cursor > 0 {
					m.cursor--
					m.focusFilename = m.minions[m.cursor].Filename
					m.updateListOffset()
					m.builderViewport.SetYOffset(0)
					m.syncBuilderViewport()
				}
			case key.Matches(msg, m.keys.Down):
				if m.cursor < len(m.minions)-1 {
					m.cursor++
					m.focusFilename = m.minions[m.cursor].Filename
					m.updateListOffset()
					m.builderViewport.SetYOffset(0)
					m.syncBuilderViewport()
				}
			case key.Matches(msg, m.keys.Toggle):
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					if selected.Enabled != nil && !*selected.Enabled {
						return m, nil
					}
					if m.db != nil {
						// One serialized operation shared with the CLI
						// and the detail view: lock first, reconcile
						// inside, fresh liveness, explicit outcomes.
						m.tuiToggle(selected.Filename)
					}
					return m, nil
				}
			case key.Matches(msg, m.keys.Enter):
				if len(m.minions) > 0 {
					m.focusFilename = m.minions[m.cursor].Filename
					m.state = stateDetail
					m.builderViewport.SetYOffset(0)
					m.syncBuilderViewport()
				}
			case key.Matches(msg, m.keys.Env):
				envData, err := os.ReadFile(config.EnvPath)
				if err == nil {
					m.textArea.SetValue(string(envData))
				} else {
					m.textArea.SetValue("")
				}
				m.textArea.Focus()
				cmds = append(cmds, textarea.Blink)
				m.state = stateEnv
				m.syncBuilderViewport()
				return m, tea.Batch(cmds...)
			case key.Matches(msg, m.keys.New):
				m.builderData = initBuilderData(nil)
				m.refreshBuilderRows()
				m.dirty = false
				m.builderCursor = 0
				m.editMode = true
				m.textInput.Reset()
				m.textInput.Prompt = "> "
				if len(m.builderRows) > 0 {
					m.textInput.SetValue(m.builderRows[0].Value)
				}
				m.textInput.Focus()
				cmds = append(cmds, textinput.Blink)
				m.state = stateForm
				m.syncBuilderViewport()
				return m, tea.Batch(cmds...)
			case key.Matches(msg, m.keys.Delete):
				if len(m.minions) > 0 {
					m.confirmDelete = true
					m.syncBuilderViewport()
					return m, tea.Batch(cmds...)
				}
			case key.Matches(msg, m.keys.Run):
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					m.focusFilename = selected.Filename

					if m.db != nil {
						// Always attempt: tuiQueueRun reconciles a
						// dead daemon's stale active rows first and
						// re-checks activity inside the lock, so a
						// crashed job resumes instead of never.
						m.tuiQueueRun(selected.Filename)
					}

					m.state = stateLogs
					m.logContent = ""
					m.logViewport.SetContent("")
					m.tailing = true

					logChan = make(chan string, 100)
					ctx := context.Background()

					cmds = append(cmds, tailLogCmd(ctx, selected, logChan), listenForLogs(logChan))
					return m, tea.Batch(cmds...)
				}
			case key.Matches(msg, m.keys.Stop):
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					if m.activeJobs[selected.Filename] && m.db != nil {
						fn := selected.Filename
						m.stoppingMinions[fn] = true
						go func() { _ = m.db.QueueAbort(fn) }()
					}
					return m, nil
				}
			case key.Matches(msg, m.keys.Log):
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					m.focusFilename = selected.Filename
					m.state = stateLogs
					m.logContent = ""
					m.logViewport.SetContent("")
					m.tailing = true

					logChan = make(chan string, 100)
					ctx := context.Background()

					cmds = append(cmds, tailLogCmd(ctx, selected, logChan), listenForLogs(logChan))
					return m, tea.Batch(cmds...)
				}
			case key.Matches(msg, m.keys.Edit):
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					m.focusFilename = selected.Filename
					rawMinion := loadRawMinionForEditing(selected.Filename)
					if rawMinion == nil {
						rawMinion = selected // Fallback
					}

					m.builderData = initBuilderData(rawMinion)
					m.refreshBuilderRows()
					m.dirty = false
					m.builderCursor = 0
					m.editMode = false
					m.state = stateForm
					m.syncBuilderViewport()
					return m, nil
				}
			}
		} else if m.state == stateEnv {
			var taCmd tea.Cmd
			m.textArea, taCmd = m.textArea.Update(msg)
			cmds = append(cmds, taCmd)

			if key.Matches(msg, m.keys.Back) {
				// Save env
				_ = os.WriteFile(config.EnvPath, []byte(m.textArea.Value()), 0644)
				_ = godotenv.Overload(config.EnvPath) // Hot reload without restart

				m.textArea.Blur()
				m.state = stateDashboard
				m.loadState()
				m.syncBuilderViewport()
			}
		} else if m.state == stateLogs {
			m.logViewport, cmd = m.logViewport.Update(msg)
			cmds = append(cmds, cmd)

			// Allow pressing 's' to stop a minion even while viewing logs!
			if key.Matches(msg, m.keys.Stop) {
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					if m.activeJobs[selected.Filename] && m.db != nil {
						fn := selected.Filename
						m.stoppingMinions[fn] = true
						go func() { _ = m.db.QueueAbort(fn) }()
						// Inject a bright orange line into the logs so user knows it worked
						m.logContent += lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Render("[System] Stopping...") + "\n"
						m.logViewport.SetContent(m.logContent)
						m.logViewport.GotoBottom()
					}
				}
			}
		} else if m.state == stateDetail {
			switch {
			case key.Matches(msg, m.keys.Back):
				m.state = stateDashboard
				m.loadState()
				m.syncBuilderViewport()
			case key.Matches(msg, m.keys.Up):
				m.builderViewport.LineUp(1)
			case key.Matches(msg, m.keys.Down):
				m.builderViewport.LineDown(1)
			case key.Matches(msg, m.keys.Toggle):
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					if selected.Enabled != nil && !*selected.Enabled {
						return m, nil
					}
					if m.db != nil {
						// Same serialized operation as the dashboard
						// and the CLI — no reconcile-before-lock and
						// no swallowed spawn failures here.
						m.tuiToggle(selected.Filename)
					}
					return m, nil
				}
			case key.Matches(msg, m.keys.Run):
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					m.focusFilename = selected.Filename
					if m.db != nil {
						// Always attempt: tuiQueueRun reconciles a
						// dead daemon's stale active rows first and
						// re-checks activity inside the lock, so a
						// crashed job resumes instead of never.
						m.tuiQueueRun(selected.Filename)
					}
					m.state = stateLogs
					m.logContent = ""
					m.logViewport.SetContent("")
					m.tailing = true
					logChan = make(chan string, 100)
					ctx := context.Background()
					cmds = append(cmds, tailLogCmd(ctx, selected, logChan), listenForLogs(logChan))
					return m, tea.Batch(cmds...)
				}
			case key.Matches(msg, m.keys.Stop):
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					if m.activeJobs[selected.Filename] && m.db != nil {
						fn := selected.Filename
						m.stoppingMinions[fn] = true
						go func() { _ = m.db.QueueAbort(fn) }()
					}
					return m, nil
				}
			case key.Matches(msg, m.keys.Log):
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					m.focusFilename = selected.Filename
					m.state = stateLogs
					m.logContent = ""
					m.logViewport.SetContent("")
					m.tailing = true
					logChan = make(chan string, 100)
					ctx := context.Background()
					cmds = append(cmds, tailLogCmd(ctx, selected, logChan), listenForLogs(logChan))
					return m, tea.Batch(cmds...)
				}
			case key.Matches(msg, m.keys.Edit):
				if len(m.minions) > 0 {
					selected := m.minions[m.cursor]
					m.focusFilename = selected.Filename
					rawMinion := loadRawMinionForEditing(selected.Filename)
					if rawMinion == nil {
						rawMinion = selected
					}
					m.builderData = initBuilderData(rawMinion)
					m.refreshBuilderRows()
					m.dirty = false
					m.builderCursor = 0
					m.editMode = false
					m.state = stateForm
					m.syncBuilderViewport()
					return m, nil
				}
			}
		}

	case logMsg:
		// logContent replaces testLog
		m.logContent += string(msg) + "\n"
		m.logViewport.SetContent(m.logContent)
		m.logViewport.GotoBottom()
		cmds = append(cmds, listenForLogs(logChan))

	case reloadMsg:
		m.loadState()

	case tickActiveJobsMsg:
		if m.db != nil {
			m.activeJobs, _ = m.db.GetActiveJobs()
			m.upCount = 0
			activeMinions, _ := m.db.GetActiveMinions()
			for _, mc := range m.minions {
				if mc.Enabled != nil && !*mc.Enabled {
					continue
				}
				if activeMinions[mc.Filename] {
					m.upCount++
				}
			}
			// Refresh bosses/workers from tell cross-ref
			bosses := make(map[string][]string)
			workers := make(map[string][]string)
			for _, mc := range m.minions {
				for _, tell := range mc.Tell {
					targetRaw, ok := tell["minion"]
					if !ok {
						continue
					}
					targetName := fmt.Sprintf("%v", targetRaw)
					for _, target := range m.minions {
						normTarget := strings.TrimSuffix(strings.TrimSuffix(targetName, ".yaml"), ".yml")
						normFilename := strings.TrimSuffix(strings.TrimSuffix(target.Filename, ".yaml"), ".yml")
						if normTarget == normFilename {
							bosses[target.Filename] = append(bosses[target.Filename], mc.Name)
							workers[mc.Filename] = append(workers[mc.Filename], target.Name)
							break
						}
					}
				}
			}
			m.bosses = bosses
			m.workers = workers
			// Refresh character states
			for _, mc := range m.minions {
				pd, _ := m.db.GetCharacterState(mc.Filename)
				if pd.HairStyle != "" {
					m.characterStates[mc.Filename] = pd
				}
			}
			// Clean up stopping flags for jobs that completed
			for fn := range m.stoppingMinions {
				if !m.activeJobs[fn] {
					delete(m.stoppingMinions, fn)
				}
			}
		}

		m.charTick++
		started := false
		if m.db != nil && m.focusFilename != "" {
			started = m.db.GetMinionStatus(m.focusFilename)
		}
		disabled := false
		for _, mc := range m.minions {
			if mc.Filename == m.focusFilename {
				disabled = mc.Enabled != nil && !*mc.Enabled
				break
			}
		}
		if !disabled && started && !m.isBlinking && rand.Intn(7) == 0 {
			m.isBlinking = true
			m.blinkEnd = m.charTick + 1
		}
		if m.isBlinking && m.charTick >= m.blinkEnd {
			m.isBlinking = false
		}
		m.daemonRunning = config.DaemonRunning()

		return m, tickActiveJobs()
	}

	m.logSpinner, cmd = m.logSpinner.Update(msg)
	cmds = append(cmds, cmd)

	if m.state == stateForm || m.state == stateDashboard || m.state == stateDetail {
		var vpCmd tea.Cmd
		m.builderViewport, vpCmd = m.builderViewport.Update(msg)
		cmds = append(cmds, vpCmd)
	}

	return m, tea.Batch(cmds...)
}

func tailLogCmd(ctx context.Context, m *config.MinionConfig, ch chan string) tea.Cmd {
	return func() tea.Msg {
		go func() {
			defer close(ch)

			displayFile := strings.TrimSuffix(m.Filename, ".yaml")
			displayFile = strings.TrimSuffix(displayFile, ".yml")
			targetLog := filepath.Join(config.LogsDir, displayFile+".log")

			if _, err := os.Stat(targetLog); os.IsNotExist(err) {
				ch <- fmt.Sprintf("Log file not found at %s", targetLog)
				ch <- "This minion has not run yet."
				return
			}

			cmd := exec.CommandContext(ctx, "tail", "-n", "100", "-F", targetLog)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				ch <- fmt.Sprintf("Error creating stdout pipe: %v", err)
				return
			}

			if err := cmd.Start(); err != nil {
				ch <- fmt.Sprintf("Error starting tail: %v", err)
				return
			}

			scanner := bufio.NewScanner(stdout)
			for scanner.Scan() {
				ch <- scanner.Text()
			}

			_ = cmd.Wait()
		}()
		return nil
	}
}

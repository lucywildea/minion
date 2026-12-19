package minion

import (
	"fmt"
	"os"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"minion/internal/config"
	"minion/internal/tui"
)

var rootCmd = &cobra.Command{
	Use:     "minion",
	Short:   "Minion is an AI web monitoring agent",
	Version: "4.6.0",
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		// The transition markers (MINION_DAEMON_SPAWNED / MINION_TRANSITION)
		// are single-shot: they are consumed by the exact process they were
		// set for and then removed, so ordinary commands spawned later —
		// including from this process — reconcile normally instead of
		// inheriting a skip.
		daemonSpawnedThisProcess = daemonSpawnedByDetach()
		transitionThisProcess = spawnedByTransition()
		inTransitionWindow := daemonSpawnedThisProcess || transitionThisProcess
		os.Unsetenv(daemonSpawnedEnv)
		os.Unsetenv(transitionEnv)

		// The `run` family skips reconciliation ONLY when it was spawned
		// inside a coordinated flag-write + boot window: the detached
		// daemon child (up's boot) or a TUI toggle that has already
		// reconciled and set a fresh flag before spawning `run -d`. A
		// user-invoked `run`, `run -d`, `run <file>`, or inline run still
		// reconciles: it either starts a daemon that must see truth, or
		// is an ordinary observing command.
		if cmd.Name() == "run" && inTransitionWindow {
			return nil
		}
		// Show truth no matter what: before any command, if the scheduler
		// daemon is dead, previously scheduled minions are reverted to
		// Down so the DB can never claim Up while nothing will run.
		runReconcile()
		return nil
	},
	Run: func(cmd *cobra.Command, args []string) {
		config.LoadEnv()
		tui.Start()
	},
}

func init() {
	titleStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	subStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	textStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("250"))
	pathStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	highlightStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("13")).Bold(true)

	rootCmd.Long = fmt.Sprintf(`%s

%s
It scrapes targeted websites or performs web searches, filters out junk using fast string matching,
evaluates the survivors using an LLM via OpenRouter, and sends matches to a webhook topic.

%s
  Config Folder: %s
  Secrets File:  %s
  Task Files:    %s

%s
  1. Add your API key:    %s
  2. Create a task:       %s
  3. Test it instantly:   %s
  4. Run the daemon:      %s`,
		titleStyle.Render("Minion: AI Web Monitoring Agent"),
		textStyle.Render(`Minion reads simple YAML files (representing "minions").`),
		subStyle.Render("Directory Structure"),
		pathStyle.Render("~/.config/minion/"),
		pathStyle.Render("~/.config/minion/.env"),
		pathStyle.Render("~/.config/minion/minions/*.yaml"),
		subStyle.Render("Quick Start"),
		highlightStyle.Render("nano ~/.config/minion/.env"),
		highlightStyle.Render("nano ~/.config/minion/minions/my_task.yaml"),
		highlightStyle.Render("minion run my_task"),
		highlightStyle.Render("minion run -d"),
	)
}

func Execute() {
	rootCmd.CompletionOptions.DisableDefaultCmd = true
	rootCmd.SilenceErrors = true

	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

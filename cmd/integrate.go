package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/synt4xer/takt/internal/scheduler"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/vcs"
)

func newIntegrateCmd(ctx context.Context) *cobra.Command {
	var planPath string
	var reviewPath string
	var commitMsg string
	var runID string
	var events string
	var eventsFile string

	cmd := &cobra.Command{
		Use:   "integrate <task-id>",
		Short: "Merge a GATE_PASSED task worktree onto the current branch under the state lock",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIntegrate(ctx, cmd.OutOrStdout(), planPath, reviewPath, args[0], commitMsg, runID, events, eventsFile)
		},
	}
	cmd.Flags().StringVar(&planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	cmd.Flags().StringVar(&reviewPath, "review", ".agents/REVIEW.md", "Path to review log markdown file")
	cmd.Flags().StringVar(&commitMsg, "commit-msg", "", "Optional commit message override")
	cmd.Flags().StringVar(&runID, "run-id", "", "Optional run ID for event logging")
	cmd.Flags().StringVar(&events, "events", ui.EventFormatText, "Stdout progress event format: text or json")
	cmd.Flags().StringVar(&eventsFile, "events-file", "", "Optional extra NDJSON events file path")
	return cmd
}

func runIntegrate(ctx context.Context, out interface{ Write([]byte) (int, error) }, planPath, reviewPath, taskID, commitMsg, runID, events, eventsFile string) error {
	if err := ui.ValidateEventFormat(events); err != nil {
		return err
	}
	if err := vcs.ValidateTaskID(taskID); err != nil {
		return err
	}
	repoRoot, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	if runID == "" {
		runID = telemetry.NewRunID(time.Now().UTC())
	} else if err := telemetry.ValidateRunID(runID); err != nil {
		return err
	}
	unlockShared, err := vcs.AcquireSharedOrchestratorLock(repoRoot)
	if err != nil {
		return fmt.Errorf("acquire shared orchestrator lock: %w", err)
	}
	defer unlockShared()

	emitter, err := ui.NewMultiEventEmitter(runID, os.Stdout, events, telemetry.RunEventsPath(repoRoot, runID), eventsFile)
	if err != nil {
		return err
	}
	defer func() { _ = emitter.Close() }()

	// Defer creating tasks/<taskID>.json until IntegrateTask validates lock and status.
	tracker := ui.NewStatusTrackerWithEvents("", "", nil, 1, emitter)
	tracker.SetRunMeta(runID, "integrate", telemetry.RunTaskStateDir(repoRoot, runID))
	defer tracker.Close()

	hash, intErr := scheduler.IntegrateTask(ctx, repoRoot, planPath, reviewPath, taskID, commitMsg, runID, tracker)
	if intErr != nil {
		return intErr
	}
	logOut := resolveLogWriter(out, events)
	if events == ui.EventFormatJSON {
		logOut = os.Stderr
	}
	fmt.Fprintf(logOut, "[DONE] %s integrated (%s)\n", taskID, hash)
	return nil
}

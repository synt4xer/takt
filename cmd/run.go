package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/synt4xer/takt/internal/gate"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/scheduler"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

type runDeps struct {
	getwd           func() (string, error)
	cleanWorktree   func(repoRoot, taskID string, onClean func(string)) error
	pruneStale      func(repoRoot, planPath string) error
	watchStatus     func(ctx context.Context, statusPath string, interval time.Duration) error
	readFile        func(path string) ([]byte, error)
	loadPlan        func(repoRoot, planPath string) (*plan.Plan, error)
	savePlan        func(planPath string, p *plan.Plan) error
	buildRegistry   func(repoRoot string) (*worker.Registry, error)
	runDryRun       func(repoRoot string, cfg Config, p *plan.Plan) error
	acquireLock     func(repoRoot string) (func(), error)
	acquireShared   func(repoRoot string) (func(), error)
	acquireTaskLock func(repoRoot, taskID string) (func(), error)
	preflight       func(repoRoot string, cfg Config, p *plan.Plan, registry *worker.Registry) error
	runDAG          func(ctx context.Context, repoRoot string, cfg scheduler.RunConfig, p *plan.Plan, feedback string, stats map[string]telemetry.TaskExecStats, tracker *ui.StatusTracker, runID string, registry *worker.Registry) error
	runSingleTask   func(ctx context.Context, repoRoot string, cfg scheduler.RunConfig, p *plan.Plan, feedback string, stats map[string]telemetry.TaskExecStats, tracker *ui.StatusTracker, runID string, registry *worker.Registry) error
	runShellCommand func(ctx context.Context, dir, cmd string, env []string) (string, error)
}

// resolveLogWriter returns override when set, otherwise os.Stderr for JSON event
// streams so human-readable logs never pollute NDJSON stdout, and os.Stdout for
// text mode.
func resolveLogWriter(override io.Writer, events string) io.Writer {
	if override != nil {
		return override
	}
	if strings.EqualFold(strings.TrimSpace(events), ui.EventFormatJSON) {
		return os.Stderr
	}
	return os.Stdout
}

func defaultRunDeps() runDeps {
	return runDeps{
		getwd:           os.Getwd,
		cleanWorktree:   vcs.CleanWorktree,
		pruneStale:      pruneStale,
		watchStatus:     ui.WatchStatus,
		readFile:        os.ReadFile,
		loadPlan:        plan.LoadPlanForRepo,
		savePlan:        plan.SavePlan,
		buildRegistry:   buildWorkerRegistry,
		runDryRun:       runDryRun,
		acquireLock:     vcs.AcquireOrchestratorLock,
		acquireShared:   vcs.AcquireSharedOrchestratorLock,
		acquireTaskLock: vcs.AcquireTaskLock,
		preflight:       preflightWithRegistry,
		runDAG:          scheduler.RunDAG,
		runSingleTask:   scheduler.RunSingleTask,
		runShellCommand: gate.RunShellCommand,
	}
}

func runWithDeps(ctx context.Context, cfg Config, deps runDeps) (retErr error) {
	repoRoot, err := deps.getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}

	if cfg.CleanID != "" {
		return deps.cleanWorktree(repoRoot, cfg.CleanID, func(id string) {
			telemetry.CleanTaskLogs(repoRoot, id)
		})
	}
	if cfg.PruneStale {
		return deps.pruneStale(repoRoot, cfg.PlanPath)
	}
	if cfg.Watch {
		return deps.watchStatus(ctx, cfg.StatusPath, 1*time.Second)
	}

	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if err := ui.ValidateEventFormat(cfg.Events); err != nil {
		return err
	}

	var feedbackText string
	if cfg.Feedback != "" {
		data, err := deps.readFile(cfg.Feedback)
		if err != nil {
			return fmt.Errorf("read feedback %q: %w", cfg.Feedback, err)
		}
		feedbackText = strings.TrimSpace(string(data))
	}

	p, err := deps.loadPlan(repoRoot, cfg.PlanPath)
	if err != nil {
		return err
	}
	if cfg.RunnerExplicit {
		if runner := strings.TrimSpace(cfg.Runner); runner != "" {
			p.RunnerOverride = runner
		}
	}
	plan.PromoteSharedContext(p)

	registry, err := deps.buildRegistry(repoRoot)
	if err != nil {
		return err
	}
	if cfg.DryRun {
		return deps.runDryRun(repoRoot, cfg, p)
	}

	if !cfg.RunnerExplicit && !cfg.SkipWorker && strings.TrimSpace(cfg.Runner) == "" && strings.TrimSpace(p.Runner) == "" {
		hasExplicitTaskRunner := false
		for _, t := range p.Tasks {
			if strings.TrimSpace(t.Runner) != "" {
				hasExplicitTaskRunner = true
				break
			}
		}
		if !hasExplicitTaskRunner {
			detected, derr := autoDetectRunner(cfg, registry)
			if derr != nil {
				return derr
			}
			cfg.Runner = detected
			p.RunnerOverride = detected
		}
	}

	if cfg.TaskID != "" {
		if err := vcs.ValidateTaskID(cfg.TaskID); err != nil {
			return err
		}
		sharedFn := deps.acquireShared
		if sharedFn == nil {
			sharedFn = vcs.AcquireSharedOrchestratorLock
		}
		unlockShared, lockErr := sharedFn(repoRoot)
		if lockErr != nil {
			return lockErr
		}
		defer unlockShared()

		taskFn := deps.acquireTaskLock
		if taskFn == nil {
			taskFn = vcs.AcquireTaskLock
		}
		unlockTask, taskLockErr := taskFn(repoRoot, cfg.TaskID)
		if taskLockErr != nil {
			return taskLockErr
		}
		defer unlockTask()
	} else {
		unlock, lockErr := deps.acquireLock(repoRoot)
		if lockErr != nil {
			return lockErr
		}
		defer unlock()
	}

	if err := deps.preflight(repoRoot, cfg, p, registry); err != nil {
		return err
	}
	if cfg.TaskID == "" {
		if err := deps.savePlan(cfg.PlanPath, p); err != nil {
			return err
		}
	}

	startedAt := time.Now().UTC()
	runID := strings.TrimSpace(cfg.RunID)
	if runID == "" {
		runID = telemetry.NewRunID(startedAt)
	} else if err := telemetry.ValidateRunID(runID); err != nil {
		return err
	}
	statsByID := make(map[string]telemetry.TaskExecStats, len(p.Tasks))
	taskInits := make([]ui.TaskInit, 0, len(p.Tasks))
	for _, t := range p.Tasks {
		if cfg.TaskID != "" && t.ID != cfg.TaskID {
			continue
		}
		taskInits = append(taskInits, ui.TaskInit{
			ID:       t.ID,
			Wave:     t.Wave,
			Status:   t.Status,
			Attempts: t.Attempts,
			Thinking: t.Thinking,
		})
	}
	logOut := resolveLogWriter(nil, cfg.Events)
	emitter, emitErr := ui.NewMultiEventEmitter(runID, os.Stdout, cfg.Events, telemetry.RunEventsPath(repoRoot, runID), cfg.EventsFile)
	if emitErr != nil {
		return emitErr
	}
	defer func() { _ = emitter.Close() }()

	statusPath := cfg.StatusPath
	mode := "dag"
	activeWorkers := cfg.Concurrency
	if cfg.TaskID != "" {
		// Single-task runs write per-task files under .agents/runs/<run_id>/tasks/<id>.json
		// so concurrent processes never overwrite shared .agents/status.json.
		statusPath = ""
		mode = "single_task"
		activeWorkers = 1
	}
	tracker := ui.NewStatusTrackerWithEvents(statusPath, p.FeatureBranch, taskInits, plan.MaxAttempts, emitter)
	tracker.SetRunMeta(runID, mode, telemetry.RunTaskStateDir(repoRoot, runID))
	tracker.MarkRunStarted(activeWorkers)
	defer func() {
		status := "DONE"
		errMsg := ""
		if retErr != nil {
			status = "FAILED"
			errMsg = retErr.Error()
		}
		tracker.MarkRunFinished(status, errMsg)
		tracker.Close()
		if len(p.Tasks) > 0 {
			fmt.Fprint(logOut, telemetry.FormatExecutionSummary(p.Tasks, statsByID))
		}
		if cfg.ReportPath != "" && cfg.TaskID == "" {
			if repErr := telemetry.WriteRunReport(cfg.ReportPath, p, statsByID, startedAt, retErr); repErr != nil {
				fmt.Fprintf(os.Stderr, "[WARN] write run report %q: %v\n", cfg.ReportPath, repErr)
			}
		}
		telemetry.PruneOldRuns(repoRoot, telemetry.MaxArchivedRuns)
	}()

	runCfg := scheduler.RunConfig{
		PlanPath:      cfg.PlanPath,
		ReviewPath:    cfg.ReviewPath,
		Concurrency:   cfg.Concurrency,
		Timeout:       cfg.Timeout,
		IdleTimeout:   cfg.IdleTimeout,
		TaskID:        cfg.TaskID,
		SkipWorker:    cfg.SkipWorker,
		SkipFinal:     cfg.SkipFinal,
		NoFinalChecks: cfg.NoFinalChecks,
		NoIntegrate:   cfg.NoIntegrate,
		Feedback:      cfg.Feedback,
		CommitMsg:     cfg.CommitMsg,
		Sandbox:       cfg.Sandbox,
		Runner:        cfg.Runner,
		Events:        cfg.Events,
		LogWriter:     logOut,
	}
	// Wire live renderer (TTY unless --plain).
	liveRenderer = ui.NewLiveProgressRendererForStdout(cfg.Plain)
	defer liveRenderer.Close()
	if cfg.MaxTokens > 0 {
		ctx = scheduler.WithMaxTokens(ctx, cfg.MaxTokens)
	}

	if cfg.TaskID == "" {
		if err := deps.runDAG(ctx, repoRoot, runCfg, p, feedbackText, statsByID, tracker, runID, registry); err != nil {
			return err
		}
	} else {
		if err := deps.runSingleTask(ctx, repoRoot, runCfg, p, feedbackText, statsByID, tracker, runID, registry); err != nil {
			return err
		}
	}

	if shouldRunFinalChecks(cfg, p) {
		fmt.Fprintln(logOut, "==> Running final_checks")
		for _, cmdStr := range p.FinalChecks {
			fmt.Fprintf(logOut, "  $ %s\n", cmdStr)
			if out, err := deps.runShellCommand(ctx, repoRoot, cmdStr, nil); err != nil {
				tracker.EmitFinalCheck(cmdStr, false, err.Error())
				return fmt.Errorf("final_check %q failed: %w\n%s", cmdStr, err, gate.TrimTailLines(out, 45))
			}
			tracker.EmitFinalCheck(cmdStr, true, "")
		}
	} else if !cfg.SkipFinal && !cfg.NoFinalChecks && len(p.FinalChecks) > 0 && !plan.AllTasksDone(p.Tasks) {
		fmt.Fprintln(logOut, "==> Skipping final_checks (not all tasks are DONE)")
	}

	if cfg.AutoClean && plan.AllTasksDone(p.Tasks) {
		fmt.Fprintln(logOut, "==> Auto-cleaning DONE task worktrees")
		for _, t := range p.Tasks {
			if t.Status != plan.StatusDone {
				continue
			}
			if err := deps.cleanWorktree(repoRoot, t.ID, func(id string) {
				telemetry.CleanTaskLogs(repoRoot, id)
			}); err != nil {
				return fmt.Errorf("auto-clean %s: %w", t.ID, err)
			}
		}
	}

	return nil
}

func pruneStale(repoRoot, planPath string) error {
	activeTasks := make(map[string]bool)
	var doneTasks []string
	planLoaded := false

	if p, err := plan.LoadPlan(planPath); err == nil {
		planLoaded = true
		for _, t := range p.Tasks {
			if t.ID == "" {
				continue
			}
			if t.Status == plan.StatusDone {
				doneTasks = append(doneTasks, t.ID)
			} else {
				activeTasks[t.ID] = true
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else {
		fmt.Fprintf(os.Stderr, "[WARN] plan %q not found; running git worktree prune only\n", planPath)
	}

	onClean := func(id string) { telemetry.CleanTaskLogs(repoRoot, id) }
	return vcs.PruneStaleWorktrees(repoRoot, planLoaded, activeTasks, doneTasks, onClean, onClean)
}

func shouldRunFinalChecks(cfg Config, p *plan.Plan) bool {
	if cfg.SkipFinal || cfg.NoFinalChecks || len(p.FinalChecks) == 0 {
		return false
	}
	return plan.AllTasksDone(p.Tasks)
}

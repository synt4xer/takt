package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/scheduler"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

// subcommandDeps groups filesystem and orchestration hooks for subcommands so
// tests can inject failures without touching process-global state.
type subcommandDeps struct {
	getwd         func() (string, error)
	readFile      func(string) ([]byte, error)
	loadPlan      func(repoRoot, planPath string) (*plan.Plan, error)
	savePlan      func(planPath string, p *plan.Plan) error
	runCtx        func(context.Context, Config) error
	appendControl func(repoRoot string, cmd scheduler.ControlCommand) error
}

func defaultSubcommandDeps() subcommandDeps {
	return subcommandDeps{
		getwd:         os.Getwd,
		readFile:      os.ReadFile,
		loadPlan:      plan.LoadPlanForRepo,
		savePlan:      plan.SavePlan,
		runCtx:        runCtx,
		appendControl: scheduler.AppendControlCommand,
	}
}

func newRetryCmd() *cobra.Command {
	var planPath string
	var reset bool

	cmd := &cobra.Command{
		Use:   "retry <task-id>",
		Short: "Reset a failed or blocked task back to TODO",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRetry(cmd.OutOrStdout(), planPath, reset, args[0])
		},
	}
	cmd.Flags().StringVar(&planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	cmd.Flags().BoolVar(&reset, "reset", false, "Reset attempts count and commit_hash to zero/empty")
	return cmd
}

func runRetry(out io.Writer, planPath string, reset bool, rawTaskID string) error {
	return runRetryWithDeps(out, planPath, reset, rawTaskID, defaultSubcommandDeps())
}

func runRetryWithDeps(out io.Writer, planPath string, reset bool, rawTaskID string, deps subcommandDeps) error {
	taskID := strings.TrimSpace(rawTaskID)
	repoRoot, err := deps.getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	unlock, err := vcs.AcquireOrchestratorLock(repoRoot)
	if err != nil {
		unlockShared, sharedErr := vcs.AcquireSharedOrchestratorLock(repoRoot)
		if sharedErr == nil {
			defer unlockShared()
			unlockTask, taskErr := vcs.AcquireTaskLock(repoRoot, taskID)
			if taskErr != nil {
				return fmt.Errorf("task %s is currently locked: %w", taskID, taskErr)
			}
			defer unlockTask()
			found := false
			patchErr := plan.PatchTaskStatusWithLock(planPath, repoRoot, taskID, func(task *plan.Task) {
				task.Status = plan.StatusTodo
				task.LastError = ""
				if reset {
					task.Attempts = 0
					task.CommitHash = ""
				}
				found = true
			})
			if patchErr != nil {
				return patchErr
			}
			if !found {
				return fmt.Errorf("task %q not found in %s", taskID, planPath)
			}
			fmt.Fprintf(out, "[RETRY] %s reset to TODO in %s (reset=%v)\n", taskID, planPath, reset)
			return nil
		}
		if deps.appendControl == nil {
			deps.appendControl = scheduler.AppendControlCommand
		}
		if cerr := deps.appendControl(repoRoot, scheduler.ControlCommand{Action: scheduler.ControlActionRetry, TaskID: taskID}); cerr != nil {
			return fmt.Errorf("orchestrator lock already held by another running takt process: %w (enqueue control: %v)", err, cerr)
		}
		fmt.Fprintf(out, "[RETRY] queued (orchestrator busy) %s in %s\n", taskID, scheduler.ControlFilePath(repoRoot))
		return nil
	}
	defer unlock()
	p, err := deps.loadPlan(repoRoot, planPath)
	if err != nil {
		return err
	}
	found := false
	for i := range p.Tasks {
		if p.Tasks[i].ID == taskID {
			p.Tasks[i].Status = plan.StatusTodo
			p.Tasks[i].LastError = ""
			if reset {
				p.Tasks[i].Attempts = 0
				p.Tasks[i].CommitHash = ""
			}
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("task %q not found in %s", taskID, planPath)
	}
	if err := deps.savePlan(planPath, p); err != nil {
		return err
	}
	fmt.Fprintf(out, "[RETRY] %s reset to TODO in %s (reset=%v)\n", taskID, planPath, reset)
	return nil
}

func newApproveScopeCmd() *cobra.Command {
	var planPath string

	cmd := &cobra.Command{
		Use:   "approve-scope <task-id> <file>",
		Short: "Add an approved writable file to a task and reset BLOCKED status to TODO",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runApproveScope(cmd.OutOrStdout(), planPath, args[0], args[1])
		},
	}
	cmd.Flags().StringVar(&planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	return cmd
}

func runApproveScope(out io.Writer, planPath, rawTaskID, rawFile string) error {
	return runApproveScopeWithDeps(out, planPath, rawTaskID, rawFile, defaultSubcommandDeps())
}

func runApproveScopeWithDeps(out io.Writer, planPath, rawTaskID, rawFile string, deps subcommandDeps) error {
	taskID := strings.TrimSpace(rawTaskID)
	newFile := vcs.NormalizeRelPath(rawFile)
	if newFile == "" {
		return errors.New("approved file path must not be empty")
	}
	repoRoot, err := deps.getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	unlock, err := vcs.AcquireOrchestratorLock(repoRoot)
	if err != nil {
		unlockShared, sharedErr := vcs.AcquireSharedOrchestratorLock(repoRoot)
		if sharedErr == nil {
			defer unlockShared()
			unlockTask, taskErr := vcs.AcquireTaskLock(repoRoot, taskID)
			if taskErr != nil {
				return fmt.Errorf("task %s is currently locked: %w", taskID, taskErr)
			}
			defer unlockTask()
			found := false
			patchErr := plan.PatchTaskStatusWithLock(planPath, repoRoot, taskID, func(task *plan.Task) {
				exists := false
				for _, wf := range task.WritableFiles {
					if vcs.NormalizeRelPath(wf) == newFile {
						exists = true
						break
					}
				}
				if !exists {
					task.WritableFiles = append(task.WritableFiles, newFile)
				}
				if task.Status == plan.StatusBlocked {
					task.Status = plan.StatusTodo
					task.LastError = ""
				}
				found = true
			})
			if patchErr != nil {
				return patchErr
			}
			if !found {
				return fmt.Errorf("task %q not found in %s", taskID, planPath)
			}
			fmt.Fprintf(out, "[APPROVE-SCOPE] %s: added %q and set status TODO in %s\n", taskID, newFile, planPath)
			return nil
		}
		if deps.appendControl == nil {
			deps.appendControl = scheduler.AppendControlCommand
		}
		if cerr := deps.appendControl(repoRoot, scheduler.ControlCommand{Action: scheduler.ControlActionApproveScope, TaskID: taskID, File: newFile}); cerr != nil {
			return fmt.Errorf("orchestrator lock already held by another running takt process: %w (enqueue control: %v)", err, cerr)
		}
		fmt.Fprintf(out, "[APPROVE-SCOPE] queued (orchestrator busy) %s: added %q in %s\n", taskID, newFile, scheduler.ControlFilePath(repoRoot))
		return nil
	}
	defer unlock()
	p, err := deps.loadPlan(repoRoot, planPath)
	if err != nil {
		return err
	}
	found := false
	for i := range p.Tasks {
		if p.Tasks[i].ID == taskID {
			exists := false
			for _, wf := range p.Tasks[i].WritableFiles {
				if vcs.NormalizeRelPath(wf) == newFile {
					exists = true
					break
				}
			}
			if !exists {
				p.Tasks[i].WritableFiles = append(p.Tasks[i].WritableFiles, newFile)
			}
			if p.Tasks[i].Status == plan.StatusBlocked {
				p.Tasks[i].Status = plan.StatusTodo
				p.Tasks[i].LastError = ""
			}
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("task %q not found in %s", taskID, planPath)
	}
	if err := deps.savePlan(planPath, p); err != nil {
		return err
	}
	fmt.Fprintf(out, "[APPROVE-SCOPE] %s: added %q and set status TODO in %s\n", taskID, newFile, planPath)
	return nil
}

type inspectOptions struct {
	lines    int
	showDiff bool
	raw      bool
}

func newInspectCmd() *cobra.Command {
	var planPath string
	var lines int
	var showDiff bool
	var rawLogs bool

	cmd := &cobra.Command{
		Use:   "inspect <task-id>",
		Short: "Print task status, files, usage, last error, diff, and log tail",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInspectWithOptions(cmd.OutOrStdout(), planPath, args[0], inspectOptions{
				lines:    lines,
				showDiff: showDiff,
				raw:      rawLogs,
			}, defaultSubcommandDeps())
		},
	}
	cmd.Flags().StringVar(&planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	cmd.Flags().IntVar(&lines, "lines", 20, "Number of tail lines to show from the task log")
	cmd.Flags().BoolVar(&showDiff, "diff", false, "Show commit diff or active worktree diff for the task")
	cmd.Flags().BoolVar(&rawLogs, "raw", false, "Print raw JSONL log lines instead of formatted readable lines")
	return cmd
}

func runInspect(out io.Writer, planPath, rawTaskID string) error {
	return runInspectWithDeps(out, planPath, rawTaskID, defaultSubcommandDeps())
}

func runInspectWithDeps(out io.Writer, planPath, rawTaskID string, deps subcommandDeps) error {
	return runInspectWithOptions(out, planPath, rawTaskID, inspectOptions{lines: 20}, deps)
}

func runInspectWithOptions(out io.Writer, planPath, rawTaskID string, opts inspectOptions, deps subcommandDeps) error {
	if opts.lines <= 0 {
		return fmt.Errorf("--lines must be greater than 0")
	}
	taskID := strings.TrimSpace(rawTaskID)
	repoRoot, err := deps.getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	p, err := deps.loadPlan(repoRoot, planPath)
	if err != nil {
		return err
	}
	for _, t := range p.Tasks {
		if t.ID != taskID {
			continue
		}
		fmt.Fprintf(out, "Task: %s (%s)\n", t.ID, t.Title)
		fmt.Fprintf(out, "Status: %s | Wave: %d | Attempts: %d | Thinking: %s | Model: %s\n",
			t.Status, t.Wave, t.Attempts, t.Thinking, t.Model)
		fmt.Fprintf(out, "WritableFiles: %s\n", strings.Join(t.WritableFiles, ", "))
		fmt.Fprintf(out, "ContextFiles:  %s\n", strings.Join(t.ContextFiles, ", "))
		if t.Usage != nil {
			fmt.Fprintf(out, "Usage: %s\n", t.Usage.Summary())
		}
		if t.LastError != "" {
			fmt.Fprintf(out, "LastError:\n%s\n", t.LastError)
		}
		logPath := resolveInspectLogPath(repoRoot, planPath, t.ID)
		if logPath != "" {
			tail := ui.ReadLastLogLines(logPath, opts.lines)
			if !opts.raw {
				tail = worker.FormatReadableLogLines(tail)
			}
			fmt.Fprintf(out, "LogTail (%s):\n%s\n", logPath, strings.Join(tail, "\n"))
		}
		if opts.showDiff {
			if err := writeInspectDiff(out, repoRoot, t); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("task %q not found in %s", taskID, planPath)
}

func resolveInspectLogPath(repoRoot, planPath, taskID string) string {
	planDir := filepath.Dir(planPath)
	if !filepath.IsAbs(planDir) {
		planDir = filepath.Join(repoRoot, planDir)
	}
	active := filepath.Join(planDir, "logs", fmt.Sprintf("%s.log", taskID))
	if info, err := os.Stat(active); err == nil && !info.IsDir() {
		return active
	}

	runsDirs := []string{filepath.Join(repoRoot, ".agents", "runs")}
	if alt := filepath.Join(planDir, "runs"); alt != runsDirs[0] {
		runsDirs = append(runsDirs, alt)
	}
	bestPath := ""
	bestMod := int64(-1)
	bestName := ""
	for _, runsDir := range runsDirs {
		entries, err := os.ReadDir(runsDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			candidate := filepath.Join(runsDir, entry.Name(), "logs", fmt.Sprintf("%s.log", taskID))
			info, err := os.Stat(candidate)
			if err != nil || info.IsDir() {
				continue
			}
			mod := info.ModTime().UnixNano()
			if bestPath == "" || mod > bestMod || (mod == bestMod && entry.Name() > bestName) {
				bestPath = candidate
				bestMod = mod
				bestName = entry.Name()
			}
		}
	}
	return bestPath
}

func writeInspectDiff(out io.Writer, repoRoot string, t plan.Task) error {
	if commit := strings.TrimSpace(t.CommitHash); commit != "" {
		fmt.Fprintf(out, "Diff (commit %s):\n", commit)
		diff, err := vcs.GitOutput(repoRoot, "show", commit)
		if err != nil {
			return fmt.Errorf("git show %s: %w", commit, err)
		}
		fmt.Fprint(out, diff)
		if diff != "" && !strings.HasSuffix(diff, "\n") {
			fmt.Fprintln(out)
		}
		return nil
	}

	worktree := filepath.Join(repoRoot, ".worktrees", t.ID)
	if info, err := os.Stat(worktree); err != nil || !info.IsDir() {
		fmt.Fprintf(out, "Diff: no commit hash or worktree found for %s\n", t.ID)
		return nil
	}
	fmt.Fprintf(out, "Diff (worktree %s):\n", worktree)
	diff, err := vcs.GitOutput(repoRoot, "-C", worktree, "diff")
	if err != nil {
		return fmt.Errorf("git -C %s diff: %w", worktree, err)
	}
	fmt.Fprint(out, diff)
	if diff != "" && !strings.HasSuffix(diff, "\n") {
		fmt.Fprintln(out)
	}
	return nil
}

func newResumeCmd(ctx context.Context) *cobra.Command {
	var cfg Config

	cmd := &cobra.Command{
		Use:   "resume",
		Short: "Reset IN_PROGRESS tasks back to TODO and resume orchestration",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runResume(ctx, cmd.OutOrStdout(), cfg)
		},
	}
	bindRunFlags(cmd, &cfg)
	return cmd
}

func runResume(ctx context.Context, out io.Writer, cfg Config) error {
	return runResumeWithDeps(ctx, out, cfg, defaultSubcommandDeps())
}

func newPauseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pause",
		Short: "Enqueue a pause command for the active orchestrator run",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			repoRoot, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("getwd: %w", err)
			}
			if err := scheduler.AppendControlCommand(repoRoot, scheduler.ControlCommand{Action: scheduler.ControlActionPause}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "[PAUSE] queued in %s\n", scheduler.ControlFilePath(repoRoot))
			return nil
		},
	}
}

func runResumeWithDeps(ctx context.Context, out io.Writer, cfg Config, deps subcommandDeps) error {
	repoRoot, err := deps.getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	unlock, lockErr := vcs.AcquireOrchestratorLock(repoRoot)
	if lockErr != nil {
		if deps.appendControl == nil {
			deps.appendControl = scheduler.AppendControlCommand
		}
		if cerr := deps.appendControl(repoRoot, scheduler.ControlCommand{Action: scheduler.ControlActionResume}); cerr != nil {
			return fmt.Errorf("orchestrator busy: %w (enqueue resume: %v)", lockErr, cerr)
		}
		fmt.Fprintf(out, "[RESUME] queued (orchestrator busy) in %s\n", scheduler.ControlFilePath(repoRoot))
		return nil
	}
	unlock()
	p, err := deps.loadPlan(repoRoot, cfg.PlanPath)
	if err != nil {
		return err
	}
	resetCount := 0
	for i := range p.Tasks {
		if p.Tasks[i].Status == plan.StatusInProgress {
			p.Tasks[i].Status = plan.StatusTodo
			resetCount++
		}
	}
	if resetCount > 0 {
		if err := deps.savePlan(cfg.PlanPath, p); err != nil {
			return err
		}
		fmt.Fprintf(out, "[RESUME] reset %d IN_PROGRESS task(s) to TODO in %s\n", resetCount, cfg.PlanPath)
	}
	return deps.runCtx(ctx, cfg)
}

func newLintCmd() *cobra.Command {
	var planPath string
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "lint",
		Short: "Lint plan for overlaps, weak checks, and critical path",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLint(cmd.OutOrStdout(), planPath, asJSON)
		},
	}
	cmd.Flags().StringVar(&planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit lint report as JSON")
	return cmd
}

func runLint(out io.Writer, planPath string, asJSON bool) error {
	return runLintWithDeps(out, planPath, asJSON, defaultSubcommandDeps())
}

func runLintWithDeps(out io.Writer, planPath string, asJSON bool, deps subcommandDeps) error {
	repoRoot, err := deps.getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	p, err := deps.loadPlan(repoRoot, planPath)
	if err != nil {
		return err
	}
	report := plan.LintPlan(p)
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		m := report.Metrics
		fmt.Fprintf(out, "Plan Lint (%s): mode=%s tasks=%d pending=%d waves=%d max_parallel=%d critical_path=%d (%s)\n",
			planPath, m.SchedulingMode, m.TotalTasks, m.PendingTasks, m.WaveCount, m.MaxWaveParallelism, m.CriticalPathDepth, strings.Join(m.CriticalPath, " -> "))
		if len(m.BottleneckTasks) > 0 {
			fmt.Fprintf(out, "Bottlenecks: %s\n", strings.Join(m.BottleneckTasks, ", "))
		}
		for _, iss := range report.Issues {
			tag := strings.ToUpper(iss.Severity)
			if iss.TaskID != "" {
				fmt.Fprintf(out, "  [%s] (%s) %s: %s\n", tag, iss.Code, iss.TaskID, iss.Message)
			} else {
				fmt.Fprintf(out, "  [%s] (%s) %s\n", tag, iss.Code, iss.Message)
			}
			if iss.Suggestion != "" {
				fmt.Fprintf(out, "         suggestion: %s\n", iss.Suggestion)
			}
		}
		if len(report.Issues) == 0 {
			fmt.Fprintln(out, "  [OK] no issues found")
		}
	}
	if !report.Valid {
		return fmt.Errorf("plan lint failed with errors")
	}
	return nil
}

func newPlanOptimizeCmd() *cobra.Command {
	var planPath string
	var writeOut bool
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "plan-optimize",
		Short: "Compact waves and serialize writable_files overlaps",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPlanOptimize(cmd.OutOrStdout(), planPath, writeOut, asJSON)
		},
	}
	cmd.Flags().StringVar(&planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	cmd.Flags().BoolVar(&writeOut, "write", false, "Write optimized plan back to --plan path")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit optimization summary as JSON")
	return cmd
}

func runPlanOptimize(out io.Writer, planPath string, writeOut, asJSON bool) error {
	return runPlanOptimizeWithDeps(out, planPath, writeOut, asJSON, defaultSubcommandDeps())
}

func runPlanOptimizeWithDeps(out io.Writer, planPath string, writeOut, asJSON bool, deps subcommandDeps) error {
	repoRoot, err := deps.getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	if writeOut {
		unlock, err := vcs.AcquireOrchestratorLock(repoRoot)
		if err != nil {
			return fmt.Errorf("orchestrator lock already held by another running takt process: %w", err)
		}
		defer unlock()
	}
	p, err := deps.loadPlan(repoRoot, planPath)
	if err != nil {
		return err
	}
	res, optPlan, err := plan.OptimizePlan(p)
	if err != nil {
		return err
	}
	if writeOut && res.Modified {
		if err := deps.savePlan(planPath, optPlan); err != nil {
			return err
		}
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	fmt.Fprintf(out, "Plan Optimize (%s): modified=%t waves=%d->%d max_parallel=%d->%d critical_path=%d\n",
		planPath, res.Modified, res.BeforeMetrics.WaveCount, res.AfterMetrics.WaveCount,
		res.BeforeMetrics.MaxWaveParallelism, res.AfterMetrics.MaxWaveParallelism, res.AfterMetrics.CriticalPathDepth)
	for _, ch := range res.Changes {
		fmt.Fprintf(out, "  - %s\n", ch)
	}
	if res.Modified {
		if writeOut {
			fmt.Fprintf(out, "Wrote optimized plan to %s\n", planPath)
		} else {
			fmt.Fprintln(out, "Dry-run only; re-run with --write to persist changes.")
		}
	} else {
		fmt.Fprintln(out, "  [OK] plan is already optimal")
	}
	return nil
}

// First-class subcommands: run, status, watch, clean, check.

func newRunCmd(ctx context.Context, runFn func(context.Context, Config) error) *cobra.Command {
	var cfg Config
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run orchestration (same as bare `takt`)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg.RunnerExplicit = cmd.Flags().Changed("runner")
			if cfg.NoFinalChecks {
				cfg.SkipFinal = true
			}
			return runFn(ctx, cfg)
		},
	}
	bindRunFlags(cmd, &cfg)
	return cmd
}

func newStatusCmd() *cobra.Command {
	var statusPath string
	var runID string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show live status snapshot or aggregated status for --run-id",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(runID) != "" {
				return runStatusForRunID(cmd.OutOrStdout(), runID, asJSON)
			}
			return runStatus(cmd.OutOrStdout(), statusPath, asJSON)
		},
	}
	cmd.Flags().StringVar(&statusPath, "status", ".agents/status.json", "Path to status JSON file")
	cmd.Flags().StringVar(&runID, "run-id", "", "Aggregate status across .agents/runs/<run-id>/tasks/*.json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit status as JSON")
	return cmd
}

func runStatusForRunID(out io.Writer, runID string, asJSON bool) error {
	if err := telemetry.ValidateRunID(runID); err != nil {
		return err
	}
	repoRoot, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	live, err := ui.AggregateRunStatus(telemetry.RunDir(repoRoot, runID), "")
	if err != nil {
		return err
	}
	for _, t := range live.Tasks {
		if t.Status == "IN_PROGRESS" && vcs.IsPIDAlive(t.PID) {
			live.ProcessAlive = true
			break
		}
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(live)
	}
	fmt.Fprint(out, ui.FormatLiveStatusTable(live))
	return nil
}

func runStatus(out io.Writer, statusPath string, asJSON bool) error {
	data, err := os.ReadFile(statusPath)
	if err != nil {
		return fmt.Errorf("read status %q: %w", statusPath, err)
	}
	var live ui.LiveStatus
	if err := json.Unmarshal(data, &live); err != nil {
		return fmt.Errorf("parse status %q: %w", statusPath, err)
	}
	if repoRoot, wdErr := os.Getwd(); wdErr == nil {
		info := vcs.InspectOrchestratorLock(repoRoot)
		live.ProcessAlive = info.Held && info.Alive
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(live)
	}
	fmt.Fprint(out, ui.FormatLiveStatusTable(live))
	return nil
}

func newWatchCmd(ctx context.Context) *cobra.Command {
	var statusPath string
	var interval int
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Watch live status until all tasks are terminal",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return ui.WatchStatus(ctx, statusPath, time.Duration(interval)*time.Second)
		},
	}
	cmd.Flags().StringVar(&statusPath, "status", ".agents/status.json", "Path to status JSON file")
	cmd.Flags().IntVar(&interval, "interval", 1, "Poll interval in seconds")
	return cmd
}

func newCleanCmd(ctx context.Context) *cobra.Command {
	var cfg Config
	cmd := &cobra.Command{
		Use:   "clean [task-id]",
		Short: "Clean worktree for a task (or prune stale worktrees)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				cfg.CleanID = args[0]
			} else {
				cfg.PruneStale = true
			}
			return runCtx(ctx, cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.PlanPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	cmd.Flags().BoolVar(&cfg.PruneStale, "prune-stale", false, "Prune stale worktrees (default when no task-id given)")
	return cmd
}

func newCheckCmd(ctx context.Context) *cobra.Command {
	var cfg Config
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Lint plan and run dry-run validation (unifies lint + dry-run)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCheckWithDeps(ctx, cmd.OutOrStdout(), cfg, asJSON, defaultSubcommandDeps())
		},
	}
	cmd.Flags().StringVar(&cfg.PlanPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	cmd.Flags().StringVar(&cfg.TaskID, "task", "", "Only check/planning for this task ID")
	cmd.Flags().BoolVar(&cfg.DryRun, "dry-run", true, "Run dry-run validation (always on for check)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit lint report as JSON")
	return cmd
}

func runCheckWithDeps(ctx context.Context, out io.Writer, cfg Config, asJSON bool, deps subcommandDeps) error {
	repoRoot, err := deps.getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	p, err := deps.loadPlan(repoRoot, cfg.PlanPath)
	if err != nil {
		return err
	}
	report := plan.LintPlan(p)
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		m := report.Metrics
		fmt.Fprintf(out, "Plan Lint (%s): mode=%s tasks=%d pending=%d waves=%d max_parallel=%d critical_path=%d (%s)\n",
			cfg.PlanPath, m.SchedulingMode, m.TotalTasks, m.PendingTasks, m.WaveCount, m.MaxWaveParallelism, m.CriticalPathDepth, strings.Join(m.CriticalPath, " -> "))
		for _, issue := range report.Issues {
			fmt.Fprintf(out, "  [%s] %s\n", issue.Severity, issue.Message)
		}
	}
	if !report.Valid {
		return fmt.Errorf("check failed: plan lint is invalid")
	}
	cfg.DryRun = true
	return runDryRun(repoRoot, cfg, p)
}

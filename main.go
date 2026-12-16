package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/synt4xer/takt/internal/gate"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/scheduler"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

var defaultWorkerRegistry = worker.NewRegistry()

// Config holds CLI flag values for takt.
type Config struct {
	PlanPath      string
	ReviewPath    string
	Concurrency   int
	Timeout       time.Duration
	IdleTimeout   time.Duration
	TaskID        string
	SkipWorker    bool
	SkipFinal     bool
	NoFinalChecks bool
	Feedback      string
	CommitMsg     string
	CleanID       string
	AutoClean     bool
	PruneStale    bool
	DryRun        bool
	ReportPath    string
	StatusPath    string
	Watch         bool
	Sandbox       bool
	Runner        string
	Events        string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		if err := runSubcommand(ctx, os.Args[1], os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cfg := parseFlags()
	if err := runCtx(ctx, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func parseFlags() Config {
	return parseFlagsFromArgs(flag.CommandLine, os.Args[1:])
}

func parseFlagsFromArgs(fs *flag.FlagSet, args []string) Config {
	var cfg Config
	fs.StringVar(&cfg.PlanPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	fs.StringVar(&cfg.ReviewPath, "review", ".agents/REVIEW.md", "Path to review log markdown file")
	fs.IntVar(&cfg.Concurrency, "concurrency", 3, "Max parallel workers per wave")
	fs.DurationVar(&cfg.Timeout, "timeout", 6*time.Minute, "Timeout per worker invocation")
	fs.DurationVar(&cfg.IdleTimeout, "idle-timeout", 2*time.Minute, "Kill worker if no stdout JSON events arrive within duration (0 disables)")
	fs.StringVar(&cfg.TaskID, "task", "", "Optional single task ID to execute")
	fs.BoolVar(&cfg.SkipWorker, "skip-worker", false, "Skip invoking worker; verify and integrate existing worktree")
	fs.BoolVar(&cfg.SkipFinal, "skip-final", false, "Skip repository-wide final_checks")
	fs.BoolVar(&cfg.NoFinalChecks, "no-final-checks", false, "Skip repository-wide final_checks")
	fs.StringVar(&cfg.Feedback, "feedback", "", "Optional file path with audit findings for -task fix runs")
	fs.StringVar(&cfg.CommitMsg, "commit-msg", "", "Optional commit message override for -task fix runs")
	fs.StringVar(&cfg.CleanID, "clean", "", "Clean worktree and wt/<id> branch for task ID and exit")
	fs.BoolVar(&cfg.AutoClean, "auto-clean", false, "Automatically clean DONE task worktrees and wt/<id> branches after all tasks finish")
	fs.BoolVar(&cfg.PruneStale, "prune-stale", false, "Clean DONE task worktrees and orphan .worktrees/* directories, then run git worktree prune")
	fs.BoolVar(&cfg.DryRun, "dry-run", false, "Validate PLAN.json, DAG, writable_files, context_files, and context budgets without executing workers or modifying git state")
	fs.StringVar(&cfg.ReportPath, "report", ".agents/last-run.json", "Path to write structured JSON run report (empty disables)")
	fs.StringVar(&cfg.StatusPath, "status", ".agents/status.json", "Path to write live atomic JSON progress status (empty disables)")
	fs.BoolVar(&cfg.Watch, "watch", false, "Watch live progress from status JSON file and exit when all tasks finish")
	fs.BoolVar(&cfg.Sandbox, "sandbox", false, "Run workers inside OS sandbox (sandbox-exec on macOS, bwrap on Linux)")
	fs.StringVar(&cfg.Runner, "runner", "pi", "Worker adapter name (pi, opencode, commandcode, kiro, kilo, cursor, copilot, claude, codex, or custom runner in orchestrator.json)")
	fs.StringVar(&cfg.Events, "events", ui.EventFormatText, "Stdout progress event format: text (human-readable) or json (NDJSON)")
	_ = fs.Parse(args)
	return cfg
}

func run(cfg Config) error {
	return runCtx(context.Background(), cfg)
}

func runCtx(ctx context.Context, cfg Config) (retErr error) {
	repoRoot, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}

	if cfg.CleanID != "" {
		return vcs.CleanWorktree(repoRoot, cfg.CleanID, func(id string) {
			telemetry.CleanTaskLogs(repoRoot, id)
		})
	}
	if cfg.PruneStale {
		return pruneStale(repoRoot, cfg.PlanPath)
	}
	if cfg.Watch {
		return ui.WatchStatus(ctx, cfg.StatusPath, 1*time.Second)
	}

	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if err := ui.ValidateEventFormat(cfg.Events); err != nil {
		return err
	}

	var feedbackText string
	if cfg.Feedback != "" {
		data, err := os.ReadFile(cfg.Feedback)
		if err != nil {
			return fmt.Errorf("read feedback %q: %w", cfg.Feedback, err)
		}
		feedbackText = strings.TrimSpace(string(data))
	}

	p, err := plan.LoadPlanForRepo(repoRoot, cfg.PlanPath)
	if err != nil {
		return err
	}
	plan.PromoteSharedContext(p)

	registry, err := buildWorkerRegistry(repoRoot)
	if err != nil {
		return err
	}

	if cfg.DryRun {
		return runDryRun(repoRoot, cfg, p)
	}

	unlock, lockErr := vcs.AcquireOrchestratorLock(repoRoot)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()

	if err := preflightWithRegistry(repoRoot, cfg, p, registry); err != nil {
		return err
	}
	if err := plan.SavePlan(cfg.PlanPath, p); err != nil {
		return err
	}

	startedAt := time.Now().UTC()
	runID := startedAt.Format("20060102T150405Z")
	statsByID := make(map[string]telemetry.TaskExecStats, len(p.Tasks))
	taskInits := make([]ui.TaskInit, len(p.Tasks))
	for i, t := range p.Tasks {
		taskInits[i] = ui.TaskInit{
			ID:       t.ID,
			Wave:     t.Wave,
			Status:   t.Status,
			Attempts: t.Attempts,
			Thinking: t.Thinking,
		}
	}
	emitter := ui.NewEventEmitter(os.Stdout, cfg.Events)
	tracker := ui.NewStatusTrackerWithEvents(cfg.StatusPath, p.FeatureBranch, taskInits, plan.MaxAttempts, emitter)
	defer func() {
		if len(p.Tasks) > 0 {
			fmt.Print(telemetry.FormatExecutionSummary(p.Tasks, statsByID))
		}
		if cfg.ReportPath != "" {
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
		Feedback:      cfg.Feedback,
		CommitMsg:     cfg.CommitMsg,
		Sandbox:       cfg.Sandbox,
		Runner:        cfg.Runner,
		Events:        cfg.Events,
	}

	if cfg.TaskID == "" {
		if err := scheduler.RunDAG(ctx, repoRoot, runCfg, p, feedbackText, statsByID, tracker, runID, registry); err != nil {
			return err
		}
	} else {
		if err := scheduler.RunSingleTask(ctx, repoRoot, runCfg, p, feedbackText, statsByID, tracker, runID, registry); err != nil {
			return err
		}
	}

	if shouldRunFinalChecks(cfg, p) {
		fmt.Println("==> Running final_checks")
		for _, cmdStr := range p.FinalChecks {
			fmt.Printf("  $ %s\n", cmdStr)
			if out, err := gate.RunShellCommand(ctx, repoRoot, cmdStr, nil); err != nil {
				return fmt.Errorf("final_check %q failed: %w\n%s", cmdStr, err, gate.TrimTailLines(out, 45))
			}
		}
	} else if !cfg.SkipFinal && !cfg.NoFinalChecks && len(p.FinalChecks) > 0 && !plan.AllTasksDone(p.Tasks) {
		fmt.Println("==> Skipping final_checks (not all tasks are DONE)")
	}

	if cfg.AutoClean && plan.AllTasksDone(p.Tasks) {
		fmt.Println("==> Auto-cleaning DONE task worktrees")
		for _, t := range p.Tasks {
			if t.Status != plan.StatusDone {
				continue
			}
			if err := vcs.CleanWorktree(repoRoot, t.ID, func(id string) {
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

func buildWorkerRegistry(repoRoot string) (*worker.Registry, error) {
	merged := make(map[string]worker.RunnerSpec)
	userSpecs, err := worker.LoadUserRunnerSpecs()
	if err != nil {
		return nil, err
	}
	for k, v := range userSpecs {
		merged[k] = v
	}
	rc, err := plan.LoadRepoConfig(repoRoot)
	if err != nil {
		return nil, err
	}
	if rc != nil {
		for k, v := range rc.Runners {
			merged[k] = v
		}
	}
	return worker.NewRegistryWithSpecs(merged), nil
}

func collectNeededRunners(cfg Config, p *plan.Plan) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(name string) {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, key)
	}

	if p != nil {
		for _, t := range p.Tasks {
			if cfg.TaskID != "" && t.ID != cfg.TaskID {
				continue
			}
			if cfg.TaskID == "" && (t.Status == plan.StatusDone || t.Status == plan.StatusBlocked) {
				continue
			}
			add(plan.ResolveTaskRunner(t, p, cfg.Runner))
		}
		if strings.TrimSpace(p.AuditorModel) != "" {
			add(plan.ResolveAuditorRunner(p, cfg.Runner))
		}
	}
	if len(out) == 0 {
		add(plan.ResolveTaskRunner(plan.Task{}, p, cfg.Runner))
	}
	return out
}

func preflight(repoRoot string, cfg Config, p *plan.Plan) error {
	return preflightWithRegistry(repoRoot, cfg, p, defaultWorkerRegistry)
}

func preflightWithRegistry(repoRoot string, cfg Config, p *plan.Plan, registry *worker.Registry) error {
	if cfg.Sandbox {
		if err := worker.CheckSandboxAvailable(); err != nil {
			return err
		}
	}
	if !cfg.SkipWorker {
		if registry == nil {
			registry = defaultWorkerRegistry
		}
		neededRunners := collectNeededRunners(cfg, p)
		checkedBins := make(map[string]bool)
		for _, runnerName := range neededRunners {
			adapter, err := registry.Get(runnerName)
			if err != nil {
				return err
			}
			if bp, ok := adapter.(worker.BinaryProvider); ok {
				bin := strings.TrimSpace(bp.BinaryName())
				if bin != "" && !checkedBins[bin] {
					checkedBins[bin] = true
					if _, err := exec.LookPath(bin); err != nil {
						return fmt.Errorf("runner %q binary %q not found in PATH", runnerName, bin)
					}
				}
			}
		}
	}

	porcelain, err := vcs.GitOutput(repoRoot, "status", "--porcelain", "-uall")
	if err != nil {
		return fmt.Errorf("git status: %w", err)
	}
	var dirty []string
	for _, line := range strings.Split(porcelain, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := vcs.ParsePorcelainPath(line)
		if f == "" || f == ".agents" || strings.HasPrefix(f, ".agents/") {
			continue
		}
		dirty = append(dirty, f)
	}
	if len(dirty) > 0 {
		return fmt.Errorf("working tree has dirty files outside .agents/: %s", strings.Join(dirty, ", "))
	}

	if err := vcs.GitRun(repoRoot, "check-ignore", "-q", ".worktrees/"); err != nil {
		return errors.New(".worktrees/ is not ignored by git (add .worktrees/ to .gitignore)")
	}

	if err := plan.ValidateBranchName(p.FeatureBranch); err != nil {
		return fmt.Errorf("invalid feature_branch: %w", err)
	}
	branch, err := vcs.GitOutput(repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return fmt.Errorf("get current branch: %w", err)
	}
	branch = strings.TrimSpace(branch)
	if branch != p.FeatureBranch {
		if err := vcs.GitRun(repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+p.FeatureBranch); err == nil {
			if err := vcs.GitRun(repoRoot, "checkout", p.FeatureBranch); err != nil {
				return fmt.Errorf("checkout %s: %w", p.FeatureBranch, err)
			}
		} else if branch == "main" || branch == "master" {
			if err := vcs.GitRun(repoRoot, "checkout", "-b", p.FeatureBranch); err != nil {
				return fmt.Errorf("create branch %s: %w", p.FeatureBranch, err)
			}
		} else {
			return fmt.Errorf("current branch is %q, expected %q (switch to %s or main/master first)", branch, p.FeatureBranch, p.FeatureBranch)
		}
	}

	if strings.TrimSpace(p.BaseCommit) == "" {
		head, err := vcs.GitOutput(repoRoot, "rev-parse", "--short", "HEAD")
		if err != nil {
			return fmt.Errorf("resolve HEAD: %w", err)
		}
		p.BaseCommit = strings.TrimSpace(head)
	}

	if err := plan.ValidateDAG(p.Tasks); err != nil {
		return err
	}

	for _, w := range plan.CheckContextBudgets(repoRoot, p) {
		fmt.Println(w)
	}
	for _, w := range probePreflightWarnings(repoRoot, p, cfg.TaskID) {
		fmt.Println(w)
	}

	return nil
}

func runDryRun(repoRoot string, cfg Config, p *plan.Plan) error {
	var errs []string

	if strings.TrimSpace(cfg.PlanPath) != "" {
		if err := plan.ValidatePlanSchema(cfg.PlanPath); err != nil {
			errs = append(errs, fmt.Sprintf("schema: %v", err))
		}
	}
	if err := plan.ValidateBranchName(p.FeatureBranch); err != nil {
		errs = append(errs, fmt.Sprintf("feature_branch: %v", err))
	}
	if err := vcs.GitRun(repoRoot, "check-ignore", "-q", ".worktrees/"); err != nil {
		errs = append(errs, ".worktrees/ is not ignored by git (add .worktrees/ to .gitignore or .git/info/exclude)")
	}
	if err := plan.ValidateDAG(p.Tasks); err != nil {
		errs = append(errs, fmt.Sprintf("dag: %v", err))
	}

	for _, cf := range p.SharedContext {
		if _, _, _, err := plan.MeasureContextFileSpec(repoRoot, cf); err != nil {
			errs = append(errs, fmt.Sprintf("shared_context %q: %v", cf, err))
		}
	}

	waves, waveErr := plan.SelectWaves(p.Tasks, cfg.TaskID)
	if waveErr != nil {
		errs = append(errs, waveErr.Error())
	} else if plan.HasDependencies(p.Tasks) {
		if err := plan.AssertDAGSiblingDisjointWritableFiles(p.Tasks); err != nil {
			errs = append(errs, fmt.Sprintf("dag: %v", err))
		}
	} else {
		for _, waveNum := range waves.Order {
			indices := waves.ByWave[waveNum]
			waveTasks := make([]plan.Task, len(indices))
			for i, idx := range indices {
				waveTasks[i] = p.Tasks[idx]
			}
			if err := plan.AssertDisjointWritableFiles(waveTasks); err != nil {
				errs = append(errs, fmt.Sprintf("wave %d: %v", waveNum, err))
			}
		}
	}

	for _, cp := range p.WorktreeCopies {
		norm := vcs.NormalizeRelPath(cp)
		if norm == "" {
			continue
		}
		if _, statErr := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(norm))); errors.Is(statErr, os.ErrNotExist) {
			errs = append(errs, fmt.Sprintf("worktree_copies path %q does not exist in repoRoot", cp))
		}
	}

	for _, t := range p.Tasks {
		if cfg.TaskID != "" && t.ID != cfg.TaskID {
			continue
		}
		if strings.TrimSpace(t.ID) == "" {
			errs = append(errs, "task with empty id")
			continue
		}
		if t.Status == plan.StatusDone {
			continue
		}
		if strings.TrimSpace(t.Title) == "" {
			errs = append(errs, fmt.Sprintf("%s: title must not be empty", t.ID))
		}
		if len(t.WritableFiles) == 0 {
			errs = append(errs, fmt.Sprintf("%s: writable_files must not be empty", t.ID))
		}
		for _, wf := range t.WritableFiles {
			if strings.TrimSpace(wf) == "" {
				errs = append(errs, fmt.Sprintf("%s: writable_files contains empty path", t.ID))
				continue
			}
			if !strings.ContainsAny(wf, "*?[") {
				parent := filepath.Dir(filepath.Clean(wf))
				if parent != "." && parent != "" {
					if _, statErr := os.Stat(filepath.Join(repoRoot, parent)); errors.Is(statErr, os.ErrNotExist) {
						fmt.Printf("[WARN] %s: parent directory %q for writable_file %q does not exist yet\n", t.ID, parent, wf)
					}
				}
			}
		}
		for _, chk := range t.TargetedChecks {
			if err := gate.ValidateShellSyntax(chk); err != nil {
				errs = append(errs, fmt.Sprintf("%s: targeted_check %v", t.ID, err))
			} else if !t.NonTestable {
				if err := gate.ValidateGoTestTargetedCheck(chk); err != nil {
					errs = append(errs, fmt.Sprintf("%s: targeted_check %v", t.ID, err))
				}
			}
		}
		for _, cp := range t.WorktreeCopies {
			norm := vcs.NormalizeRelPath(cp)
			if norm == "" {
				continue
			}
			if _, statErr := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(norm))); errors.Is(statErr, os.ErrNotExist) {
				errs = append(errs, fmt.Sprintf("%s: worktree_copies path %q does not exist in repoRoot", t.ID, cp))
			}
		}
		for _, w := range plan.CheckRequirementsReferences(repoRoot, t, p.SharedContext) {
			fmt.Println(w)
		}
		if err := plan.ValidateCommitMessage(t.CommitMessage); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", t.ID, err))
		}
		if _, err := plan.ResolveTaskTimeout(t.Timeout, cfg.Timeout); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", t.ID, err))
		}
		switch t.Status {
		case plan.StatusTodo, plan.StatusInProgress, plan.StatusGatePassed, plan.StatusIntegrateFailed, plan.StatusDone, plan.StatusBlocked:
		default:
			errs = append(errs, fmt.Sprintf("%s: invalid status %q (must be TODO, IN_PROGRESS, GATE_PASSED, INTEGRATE_FAILED, DONE, or BLOCKED)", t.ID, t.Status))
		}
		switch strings.TrimSpace(t.Thinking) {
		case "", "low", "medium", "high":
		default:
			errs = append(errs, fmt.Sprintf("%s: invalid thinking %q (must be low, medium, or high)", t.ID, t.Thinking))
		}
		for _, cf := range t.ContextFiles {
			if _, _, _, err := plan.MeasureContextFileSpec(repoRoot, cf); err != nil {
				errs = append(errs, fmt.Sprintf("%s context_file %q: %v", t.ID, cf, err))
			}
		}
	}

	for _, chk := range p.WaveChecks {
		if err := gate.ValidateShellSyntax(chk); err != nil {
			errs = append(errs, fmt.Sprintf("wave_checks %v", err))
		}
	}
	for _, chk := range p.FinalChecks {
		if err := gate.ValidateShellSyntax(chk); err != nil {
			errs = append(errs, fmt.Sprintf("final_checks %v", err))
		}
	}

	if waveErr == nil {
		for _, waveNum := range waves.Order {
			indices := waves.ByWave[waveNum]
			if len(indices) == 1 && len(p.WaveChecks) > 0 {
				t := p.Tasks[indices[0]]
				if skip, _ := gate.ShouldSkipWaveChecks(p.WaveChecks, []plan.Task{t}, nil); skip {
					fmt.Printf("[WARN] wave %d has 1 task (%s) whose targeted_checks already cover wave_checks (runner will auto-skip wave_checks)\n", waveNum, t.ID)
				}
			}
		}
	}

	for _, w := range plan.CheckContextBudgets(repoRoot, p) {
		fmt.Println(w)
	}
	for _, w := range probePreflightWarnings(repoRoot, p, cfg.TaskID) {
		fmt.Println(w)
	}

	if len(errs) > 0 {
		return fmt.Errorf("dry-run failed with %d error(s):\n  - %s", len(errs), strings.Join(errs, "\n  - "))
	}

	if histRecs, histErr := telemetry.LoadHistory(filepath.Join(repoRoot, ".agents", "history.jsonl")); histErr == nil && len(histRecs) > 0 {
		taskIDs := make([]string, 0, len(p.Tasks))
		taskPkgs := make(map[string][]string, len(p.Tasks))
		for _, t := range p.Tasks {
			if cfg.TaskID != "" && t.ID != cfg.TaskID {
				continue
			}
			taskIDs = append(taskIDs, t.ID)
			taskPkgs[t.ID] = telemetry.ExtractPackages(t.WritableFiles)
		}
		for _, rec := range telemetry.RecommendForTasks(histRecs, taskIDs, taskPkgs) {
			if rec.Bottleneck != "" {
				fmt.Printf("[HIST] %s: fail_fast=%.2f timeout=%s thinking=%s model=%s bottleneck=%s (%s)\n",
					rec.TaskID, rec.FailFastScore, rec.RecommendedTimeout, rec.RecommendedThink, rec.RecommendedModel, rec.Bottleneck, rec.Reason)
			} else {
				fmt.Printf("[HIST] %s: fail_fast=%.2f timeout=%s thinking=%s model=%s (%s)\n",
					rec.TaskID, rec.FailFastScore, rec.RecommendedTimeout, rec.RecommendedThink, rec.RecommendedModel, rec.Reason)
			}
		}
	}

	model := strings.TrimSpace(p.Model)
	if model == "" {
		model = plan.DefaultModel
	}
	waveCount := 0
	if waveErr == nil {
		waveCount = len(waves.Order)
	}
	fmt.Printf("Dry-run OK: %d task(s), %d wave(s), branch=%s, model=%s\n",
		len(p.Tasks), waveCount, p.FeatureBranch, model)
	return nil
}

func probePreflightWarnings(repoRoot string, p *plan.Plan, taskID string) []string {
	var warnings []string

	preCommitPath := filepath.Join(repoRoot, ".githooks", "pre-commit")
	if info, err := os.Stat(preCommitPath); err == nil {
		if info.Mode()&0o111 == 0 {
			warnings = append(warnings, "[WARN] .githooks/pre-commit exists but is not executable")
		}
	} else if hooksPath, hkErr := vcs.GitOutput(repoRoot, "config", "--get", "core.hooksPath"); hkErr == nil {
		if strings.TrimSpace(hooksPath) == ".githooks" {
			warnings = append(warnings, "[WARN] git core.hooksPath is \".githooks\" but .githooks/pre-commit was not found")
		}
	}

	copySeen := make(map[string]bool)
	var allCopies []string
	addCopy := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		norm := vcs.NormalizeRelPath(trimmed)
		if norm == "" || copySeen[norm] {
			return
		}
		copySeen[norm] = true
		allCopies = append(allCopies, norm)
	}
	for _, c := range p.WorktreeCopies {
		addCopy(c)
	}
	for _, t := range p.Tasks {
		if taskID != "" && t.ID != taskID {
			continue
		}
		for _, c := range t.WorktreeCopies {
			addCopy(c)
		}
	}
	for _, rel := range allCopies {
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(rel))); errors.Is(err, os.ErrNotExist) {
			warnings = append(warnings, fmt.Sprintf("[WARN] worktree_copies %q does not exist in repository root", rel))
		}
	}

	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err == nil {
		warnings = append(warnings, vcs.ProbeGoEmbedWarnings(repoRoot, allCopies)...)
	}

	return warnings
}

func runSubcommand(ctx context.Context, subcmd string, args []string) error {
	switch strings.ToLower(strings.TrimSpace(subcmd)) {
	case "retry":
		return runRetrySubcommand(args)
	case "approve-scope":
		return runApproveScopeSubcommand(args)
	case "inspect":
		return runInspectSubcommand(args)
	case "resume":
		return runResumeSubcommand(ctx, args)
	case "lint":
		return runLintSubcommand(args)
	case "plan-optimize":
		return runPlanOptimizeSubcommand(args)
	case "doctor":
		return runDoctorSubcommand(ctx, args)
	case "help":
		fmt.Println("Subcommands:")
		fmt.Println("  retry <id> [--reset] [-plan path]      Reset failed/blocked task to TODO")
		fmt.Println("  approve-scope <id> <file> [-plan path] Add file to writable_files and unblock task")
		fmt.Println("  inspect <id> [-plan path]              Print task status, errors, telemetry, and log tail")
		fmt.Println("  resume [flags...]                      Reset IN_PROGRESS tasks to TODO and resume run")
		fmt.Println("  lint [-plan path] [-json]              Lint plan for overlaps, weak checks, and critical path")
		fmt.Println("  plan-optimize [-plan path] [-write] [-json]  Compact waves and serialize writable_files overlaps")
		fmt.Println("  doctor [-runner name] [-all-runners] [-sandbox] [-json]  Run preflight & runner diagnostics")
		return nil
	default:
		return fmt.Errorf("unknown subcommand %q (expected retry, approve-scope, inspect, resume, lint, plan-optimize, doctor, or help)", subcmd)
	}
}

func parseSubcommandPlanFlag(name string, args []string) (planPath string, reset bool, positional []string, err error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.StringVar(&planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	if name == "retry" {
		fs.BoolVar(&reset, "reset", false, "Reset attempts count and commit_hash to zero/empty")
	}
	if err = fs.Parse(args); err != nil {
		return "", false, nil, err
	}
	return planPath, reset, fs.Args(), nil
}

func runRetrySubcommand(args []string) error {
	planPath, reset, pos, err := parseSubcommandPlanFlag("retry", args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return errors.New("usage: takt retry <task-id> [--reset] [-plan path]")
	}
	taskID := strings.TrimSpace(pos[0])
	repoRoot, _ := os.Getwd()
	p, err := plan.LoadPlanForRepo(repoRoot, planPath)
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
	if err := plan.SavePlan(planPath, p); err != nil {
		return err
	}
	fmt.Printf("[RETRY] %s reset to TODO in %s (reset=%v)\n", taskID, planPath, reset)
	return nil
}

func runApproveScopeSubcommand(args []string) error {
	planPath, _, pos, err := parseSubcommandPlanFlag("approve-scope", args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return errors.New("usage: takt approve-scope <task-id> <file> [-plan path]")
	}
	taskID := strings.TrimSpace(pos[0])
	newFile := vcs.NormalizeRelPath(pos[1])
	if newFile == "" {
		return errors.New("approved file path must not be empty")
	}
	repoRoot, _ := os.Getwd()
	p, err := plan.LoadPlanForRepo(repoRoot, planPath)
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
	if err := plan.SavePlan(planPath, p); err != nil {
		return err
	}
	fmt.Printf("[APPROVE-SCOPE] %s: added %q and set status TODO in %s\n", taskID, newFile, planPath)
	return nil
}

func runInspectSubcommand(args []string) error {
	planPath, _, pos, err := parseSubcommandPlanFlag("inspect", args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return errors.New("usage: takt inspect <task-id> [-plan path]")
	}
	taskID := strings.TrimSpace(pos[0])
	repoRoot, _ := os.Getwd()
	p, err := plan.LoadPlanForRepo(repoRoot, planPath)
	if err != nil {
		return err
	}
	for _, t := range p.Tasks {
		if t.ID != taskID {
			continue
		}
		fmt.Printf("Task: %s (%s)\n", t.ID, t.Title)
		fmt.Printf("Status: %s | Wave: %d | Attempts: %d | Thinking: %s | Model: %s\n",
			t.Status, t.Wave, t.Attempts, t.Thinking, t.Model)
		fmt.Printf("WritableFiles: %s\n", strings.Join(t.WritableFiles, ", "))
		fmt.Printf("ContextFiles:  %s\n", strings.Join(t.ContextFiles, ", "))
		if t.Usage != nil {
			fmt.Printf("Usage: %s\n", t.Usage.Summary())
		}
		if t.LastError != "" {
			fmt.Printf("LastError:\n%s\n", t.LastError)
		}
		logPath := filepath.Join(filepath.Dir(planPath), "logs", fmt.Sprintf("%s.log", t.ID))
		if data, readErr := os.ReadFile(logPath); readErr == nil {
			fmt.Printf("LogTail (%s):\n%s\n", logPath, gate.TrimTailLines(string(data), 15))
		}
		return nil
	}
	return fmt.Errorf("task %q not found in %s", taskID, planPath)
}

func runResumeSubcommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	cfg := parseFlagsFromArgs(fs, args)
	repoRoot, _ := os.Getwd()
	p, err := plan.LoadPlanForRepo(repoRoot, cfg.PlanPath)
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
		if err := plan.SavePlan(cfg.PlanPath, p); err != nil {
			return err
		}
		fmt.Printf("[RESUME] reset %d IN_PROGRESS task(s) to TODO in %s\n", resetCount, cfg.PlanPath)
	}
	return runCtx(ctx, cfg)
}

func runLintSubcommand(args []string) error {
	fs := flag.NewFlagSet("lint", flag.ContinueOnError)
	var planPath string
	var asJSON bool
	fs.StringVar(&planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	fs.BoolVar(&asJSON, "json", false, "Emit lint report as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	repoRoot, _ := os.Getwd()
	p, err := plan.LoadPlanForRepo(repoRoot, planPath)
	if err != nil {
		return err
	}
	report := plan.LintPlan(p)
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		m := report.Metrics
		fmt.Printf("Plan Lint (%s): mode=%s tasks=%d pending=%d waves=%d max_parallel=%d critical_path=%d (%s)\n",
			planPath, m.SchedulingMode, m.TotalTasks, m.PendingTasks, m.WaveCount, m.MaxWaveParallelism, m.CriticalPathDepth, strings.Join(m.CriticalPath, " -> "))
		if len(m.BottleneckTasks) > 0 {
			fmt.Printf("Bottlenecks: %s\n", strings.Join(m.BottleneckTasks, ", "))
		}
		for _, iss := range report.Issues {
			tag := strings.ToUpper(iss.Severity)
			if iss.TaskID != "" {
				fmt.Printf("  [%s] (%s) %s: %s\n", tag, iss.Code, iss.TaskID, iss.Message)
			} else {
				fmt.Printf("  [%s] (%s) %s\n", tag, iss.Code, iss.Message)
			}
			if iss.Suggestion != "" {
				fmt.Printf("         suggestion: %s\n", iss.Suggestion)
			}
		}
		if len(report.Issues) == 0 {
			fmt.Println("  [OK] no issues found")
		}
	}
	if !report.Valid {
		return fmt.Errorf("plan lint failed with errors")
	}
	return nil
}

func runPlanOptimizeSubcommand(args []string) error {
	fs := flag.NewFlagSet("plan-optimize", flag.ContinueOnError)
	var planPath string
	var writeOut bool
	var asJSON bool
	fs.StringVar(&planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	fs.BoolVar(&writeOut, "write", false, "Write optimized plan back to -plan path")
	fs.BoolVar(&asJSON, "json", false, "Emit optimization summary as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	repoRoot, _ := os.Getwd()
	p, err := plan.LoadPlanForRepo(repoRoot, planPath)
	if err != nil {
		return err
	}
	res, optPlan, err := plan.OptimizePlan(p)
	if err != nil {
		return err
	}
	if writeOut && res.Modified {
		if err := plan.SavePlan(planPath, optPlan); err != nil {
			return err
		}
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	fmt.Printf("Plan Optimize (%s): modified=%t waves=%d->%d max_parallel=%d->%d critical_path=%d\n",
		planPath, res.Modified, res.BeforeMetrics.WaveCount, res.AfterMetrics.WaveCount,
		res.BeforeMetrics.MaxWaveParallelism, res.AfterMetrics.MaxWaveParallelism, res.AfterMetrics.CriticalPathDepth)
	for _, ch := range res.Changes {
		fmt.Printf("  - %s\n", ch)
	}
	if res.Modified {
		if writeOut {
			fmt.Printf("Wrote optimized plan to %s\n", planPath)
		} else {
			fmt.Println("Dry-run only; re-run with -write to persist changes.")
		}
	} else {
		fmt.Println("  [OK] plan is already optimal")
	}
	return nil
}

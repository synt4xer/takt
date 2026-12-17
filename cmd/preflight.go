package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/synt4xer/takt/internal/gate"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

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

	runnerPlan := p
	if p != nil && cfg.RunnerExplicit {
		if runner := strings.TrimSpace(cfg.Runner); runner != "" {
			cloned := *p
			cloned.RunnerOverride = runner
			runnerPlan = &cloned
		}
	}

	usesPlanFallback := false
	if p != nil {
		for _, t := range p.Tasks {
			if cfg.TaskID != "" && t.ID != cfg.TaskID {
				continue
			}
			if cfg.TaskID == "" && (t.Status == plan.StatusDone || t.Status == plan.StatusBlocked) {
				continue
			}
			add(plan.ResolveTaskRunner(t, runnerPlan, cfg.Runner))
			if strings.TrimSpace(t.FallbackRunner) != "" {
				add(t.FallbackRunner)
			}
			for _, target := range t.EscalationChain {
				add(target.Runner)
			}
			if len(t.EscalationChain) == 0 && strings.TrimSpace(t.FallbackRunner) == "" && strings.TrimSpace(t.FallbackModel) == "" {
				usesPlanFallback = true
			}
		}
		if usesPlanFallback {
			if strings.TrimSpace(p.FallbackRunner) != "" {
				add(p.FallbackRunner)
			}
			for _, target := range p.EscalationChain {
				add(target.Runner)
			}
		}
		if strings.TrimSpace(p.AuditorModel) != "" {
			add(plan.ResolveAuditorRunner(runnerPlan, cfg.Runner))
		}
	}
	if len(out) == 0 {
		add(plan.ResolveTaskRunner(plan.Task{}, runnerPlan, cfg.Runner))
	}
	return out
}

func preflight(repoRoot string, cfg Config, p *plan.Plan) error {
	return preflightWithRegistry(repoRoot, cfg, p, defaultWorkerRegistry)
}

func preflightWithRegistry(repoRoot string, cfg Config, p *plan.Plan, registry *worker.Registry) error {
	logOut := resolveLogWriter(nil, cfg.Events)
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
		fmt.Fprintln(logOut, w)
	}
	for _, w := range probePreflightWarnings(repoRoot, p, cfg.TaskID) {
		fmt.Fprintln(logOut, w)
	}

	return nil
}

func runDryRun(repoRoot string, cfg Config, p *plan.Plan) error {
	logOut := resolveLogWriter(nil, cfg.Events)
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
						fmt.Fprintf(logOut, "[WARN] %s: parent directory %q for writable_file %q does not exist yet\n", t.ID, parent, wf)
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
			fmt.Fprintln(logOut, w)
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
					fmt.Fprintf(logOut, "[WARN] wave %d has 1 task (%s) whose targeted_checks already cover wave_checks (runner will auto-skip wave_checks)\n", waveNum, t.ID)
				}
			}
		}
	}

	for _, w := range plan.CheckContextBudgets(repoRoot, p) {
		fmt.Fprintln(logOut, w)
	}
	for _, w := range probePreflightWarnings(repoRoot, p, cfg.TaskID) {
		fmt.Fprintln(logOut, w)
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
				fmt.Fprintf(logOut, "[HIST] %s: fail_fast=%.2f timeout=%s thinking=%s model=%s bottleneck=%s (%s)\n",
					rec.TaskID, rec.FailFastScore, rec.RecommendedTimeout, rec.RecommendedThink, rec.RecommendedModel, rec.Bottleneck, rec.Reason)
			} else {
				fmt.Fprintf(logOut, "[HIST] %s: fail_fast=%.2f timeout=%s thinking=%s model=%s (%s)\n",
					rec.TaskID, rec.FailFastScore, rec.RecommendedTimeout, rec.RecommendedThink, rec.RecommendedModel, rec.Reason)
			}
		}
	}

	model := strings.TrimSpace(p.Model)
	if model == "" {
		model = plan.DefaultModel
	}
	if model == "" {
		model = "(runner-default)"
	}
	waveCount := 0
	if waveErr == nil {
		waveCount = len(waves.Order)
	}
	fmt.Fprintf(logOut, "Dry-run OK: %d task(s), %d wave(s), branch=%s, model=%s\n",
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

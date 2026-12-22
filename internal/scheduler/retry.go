package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/synt4xer/takt/internal/gate"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

const maxErrorTailLines = 45

func resolveRateLimitThreshold(cfg RunConfig) int {
	if cfg.RateLimitThreshold > 0 {
		return cfg.RateLimitThreshold
	}
	if raw := strings.TrimSpace(os.Getenv("TAKT_RATE_LIMIT_THRESHOLD")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return worker.DefaultRateLimitEscalationThreshold
}

// resolveRateLimitEscalationTarget maps 1-based escalation step N to chain target N-1.
func resolveRateLimitEscalationTarget(p *plan.Plan, t plan.Task, cfg RunConfig, step int) (string, string) {
	return plan.ResolveRunnerAndModelForAttempt(p, t, cfg.Runner, step+1, true)
}

// RunConfig holds execution options for the scheduler.
type RunConfig struct {
	PlanPath           string
	ReviewPath         string
	Concurrency        int
	Timeout            time.Duration
	IdleTimeout        time.Duration
	TaskID             string
	SkipWorker         bool
	SkipFinal          bool
	NoFinalChecks      bool
	NoIntegrate        bool
	Feedback           string
	CommitMsg          string
	Sandbox            bool
	Runner             string
	Events             string
	LogWriter          io.Writer
	RateLimitThreshold int
}

// logWriter resolves the destination for human-readable logs. Explicit
// LogWriter wins; otherwise JSON event mode uses stderr so stdout stays clean
// NDJSON and text mode preserves stdout.
func (cfg RunConfig) logWriter() io.Writer {
	if cfg.LogWriter != nil {
		return cfg.LogWriter
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Events), ui.EventFormatJSON) {
		return os.Stderr
	}
	return os.Stdout
}

// ClassifyRetryFailure categorizes a retry failure as "corrupted" (worktree should be reset)
// or "surgical" (targeted fixes from structured diagnostics). It returns "" when unknown.
func ClassifyRetryFailure(errCategory, prevErr string) string {
	cat := strings.ToLower(strings.TrimSpace(errCategory))
	cat = strings.NewReplacer("-", "_", " ", "_").Replace(cat)
	lowerPrev := strings.ToLower(prevErr)

	isCorruptedSignal := func(s string) bool {
		switch s {
		case "loop_detected", "loop", "timeout_with_no_progress", "scope_thrash":
			return true
		}
		return false
	}
	if isCorruptedSignal(cat) {
		return "corrupted"
	}
	// Corrupted signals in the raw error take precedence, e.g. a "timeout"
	// category whose error says timeout_with_no_progress.
	if strings.Contains(lowerPrev, "loop_detected") || strings.Contains(lowerPrev, "loop detected") ||
		strings.Contains(lowerPrev, "timeout_with_no_progress") || strings.Contains(lowerPrev, "timeout with no progress") ||
		(strings.Contains(lowerPrev, "timeout") && strings.Contains(lowerPrev, "no progress")) ||
		strings.Contains(lowerPrev, "scope_thrash") || strings.Contains(lowerPrev, "scope thrash") {
		return "corrupted"
	}
	switch cat {
	case "compile", "compile_error", "test", "test_failure", "semantic_missing_test", "semantic", "audit":
		return "surgical"
	}
	if cat == "" || cat == "gate" || cat == "unknown" {
		switch {
		case strings.Contains(lowerPrev, "semantic") && strings.Contains(lowerPrev, "test"):
			return "surgical"
		case strings.Contains(lowerPrev, "undefined:") || strings.Contains(lowerPrev, "syntax error") || strings.Contains(lowerPrev, "cannot use") || strings.Contains(lowerPrev, "compile"):
			return "surgical"
		case strings.Contains(lowerPrev, "audit"), strings.Contains(lowerPrev, "targeted_check"):
			return "surgical"
		case strings.Contains(lowerPrev, "fail"):
			return "surgical"
		}
	}
	return ""
}

var structuredErrorLineRegex = regexp.MustCompile(`^\s*(?:file://)?((?:[A-Za-z0-9_.-]+/)*[A-Za-z0-9_.-]+\.[A-Za-z0-9]+):(\d+)(?::(\d+))?:\s*(.+)$`)

// ExtractStructuredErrorLines returns up to max structured file:line[:col]: message lines from errText.
func ExtractStructuredErrorLines(errText string, max int) []string {
	if max <= 0 {
		max = 5
	}
	var out []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(errText, "\n") {
		m := structuredErrorLineRegex.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		formatted := m[1] + ":" + m[2] + ": " + strings.TrimSpace(m[4])
		if m[3] != "" {
			formatted = m[1] + ":" + m[2] + ":" + m[3] + ": " + strings.TrimSpace(m[4])
		}
		if seen[formatted] {
			continue
		}
		seen[formatted] = true
		out = append(out, formatted)
		if len(out) >= max {
			break
		}
	}
	return out
}

func resetWorktreeToHEAD(wtDir string) error {
	if err := vcs.GitRun(wtDir, "reset", "--hard", "HEAD"); err != nil {
		return err
	}
	return vcs.GitRun(wtDir, "clean", "-fd")
}

// BuildRetryHandoffContext formats diff stat and patch tail for retry attempt >= 2.
func BuildRetryHandoffContext(wtDir string, attempt int, errCategory string) string {
	return BuildRetryHandoffContextWithError(wtDir, attempt, errCategory, "")
}

// BuildRetryHandoffContextWithError formats failure category, concise previous error summary,
// diff stat, and patch tail for retry attempt >= 2.
func BuildRetryHandoffContextWithError(wtDir string, attempt int, errCategory string, prevErr string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("## Retry Handoff (Attempt %d)\n", attempt))
	if errCategory != "" {
		b.WriteString(fmt.Sprintf("- Classified Failure Category: `%s`\n", errCategory))
	}
	if trimmedErr := strings.TrimSpace(prevErr); trimmedErr != "" {
		b.WriteString("- Previous Failure Summary:\n```\n" + gate.TrimTailLines(trimmedErr, 20) + "\n```\n")
		if ClassifyRetryFailure(errCategory, trimmedErr) == "surgical" {
			if lines := ExtractStructuredErrorLines(trimmedErr, 5); len(lines) > 0 {
				b.WriteString("- Structured Diagnostics (file:line: message):\n```\n" + strings.Join(lines, "\n") + "\n```\n")
			}
		}
	}
	if statOut, err := vcs.GitOutput(wtDir, "diff", "--stat"); err == nil && strings.TrimSpace(statOut) != "" {
		b.WriteString("- Current Worktree Diff Stat:\n```\n" + strings.TrimSpace(statOut) + "\n```\n")
	}
	if diffOut, err := vcs.GitOutput(wtDir, "diff", "-U1"); err == nil && strings.TrimSpace(diffOut) != "" {
		b.WriteString("- Current Worktree Patch Tail:\n```diff\n" + gate.TrimTailLines(diffOut, 40) + "\n```\n")
	}
	return b.String()
}

// ExecuteTaskWithRetries runs a task up to plan.MaxAttempts with escalation, rate-limit backoff,
// scope-expansion fast-fail, and the deterministic gate.
func ExecuteTaskWithRetries(
	parentCtx context.Context,
	repoRoot string,
	wtDir string,
	p *plan.Plan,
	t plan.Task,
	cfg RunConfig,
	feedback string,
	planMu *sync.Mutex,
	planPath string,
	taskIdx int,
	limiter *worker.RateLimiter,
	tracker *ui.StatusTracker,
	registry *worker.Registry,
) ([]string, plan.Task, worker.UsageMetrics, error) {
	changed, updated, usage, _, err := executeTaskWithRetriesPhases(
		parentCtx, repoRoot, wtDir, p, t, cfg, feedback, planMu, planPath, taskIdx, limiter, tracker, registry, nil,
	)
	return changed, updated, usage, err
}

func executeTaskWithRetriesPhases(
	parentCtx context.Context,
	repoRoot string,
	wtDir string,
	p *plan.Plan,
	t plan.Task,
	cfg RunConfig,
	feedback string,
	planMu *sync.Mutex,
	planPath string,
	taskIdx int,
	limiter *worker.RateLimiter,
	tracker *ui.StatusTracker,
	registry *worker.Registry,
	saver *plan.PlanSaver,
) ([]string, plan.Task, worker.UsageMetrics, telemetry.PhaseDurations, error) {
	var totalUsage worker.UsageMetrics
	var phases telemetry.PhaseDurations
	if cfg.SkipWorker || t.Status == plan.StatusGatePassed || t.Status == plan.StatusIntegrateFailed {
		if !vcs.HasUncommittedWorktreeChanges(wtDir) && vcs.HasUnintegratedWorktreeCommit(repoRoot, t.ID) {
			return nil, t, totalUsage, phases, nil
		}
		auditorRunner := plan.ResolveAuditorRunner(p, cfg.Runner)
		tracker.UpdatePhase(t.ID, "gate")
		gateStart := time.Now()
		changed, err := gate.RunDeterministicGateWithRunnerAndWriter(parentCtx, wtDir, t, p.AuditorModel, registry, auditorRunner, cfg.logWriter())
		gateSec := time.Since(gateStart).Seconds()
		phases.Gate += gateSec
		tracker.RecordPhaseDuration(t.ID, "gate", gateSec)
		if err != nil {
			t.LastError = gate.TrimTailLines(err.Error(), maxErrorTailLines)
		}
		return changed, t, totalUsage, phases, err
	}

	env := worker.SanitizeWorkerEnv(os.Environ(), p.ExcludeRules, p.ForceInlineRules)
	baselineDir := wtDir
	baselineSnapshot := plan.CaptureContextFileSnapshot(baselineDir, p.SharedContext, t.ContextFiles)
	baselineSnapshot.PrefetchNeighborhood(repoRoot, p.BaseCommit, t, p.SharedContext)

	var lastErr error
	var prevErrCategory string
	rateLimitRetries := 0
	rateLimitThreshold := resolveRateLimitThreshold(cfg)
	rateLimitRunner := ""
	rateLimitStreak := 0
	rateLimitEscalationStep := 0
	if rateLimitThreshold < 1 {
		rateLimitThreshold = worker.DefaultRateLimitEscalationThreshold
	}
	for attempt := 1; attempt <= plan.MaxAttempts; attempt++ {
		if err := parentCtx.Err(); err != nil {
			return nil, t, totalUsage, phases, err
		}
		t.Attempts++
		thinking := plan.ResolveThinking(t.Thinking, attempt)
		curErrCategory := worker.ClassifyFailureReason(t.LastError)
		repeatedErr := attempt >= 2 && prevErrCategory != "" && curErrCategory != "" && prevErrCategory == curErrCategory
		if t.LastError != "" {
			prevErrCategory = curErrCategory
		}
		runnerName, model := plan.ResolveRunnerAndModelForAttempt(p, t, cfg.Runner, attempt, repeatedErr)
		if rateLimitEscalationStep > 0 {
			runnerName, model = resolveRateLimitEscalationTarget(p, t, cfg, rateLimitEscalationStep)
		}

		planMu.Lock()
		p.Tasks[taskIdx].Attempts = t.Attempts
		p.Tasks[taskIdx].LastError = t.LastError
		attempts, lastErrText := t.Attempts, t.LastError
		if cfg.TaskID == "" {
			_ = markPlanDirty(saver, planPath, p)
		}
		planMu.Unlock()
		if cfg.TaskID != "" {
			_ = plan.PatchTaskStatusWithLock(planPath, repoRoot, t.ID, func(task *plan.Task) {
				task.Attempts = attempts
				task.LastError = lastErrText
			})
		}

		var retryCtx string
		if attempt >= 2 {
			if ClassifyRetryFailure(curErrCategory, t.LastError) == "corrupted" {
				if resetErr := resetWorktreeToHEAD(wtDir); resetErr != nil {
					fmt.Fprintf(cfg.logWriter(), "[%s] auto-reset corrupted worktree failed: %v\n", t.ID, resetErr)
				} else {
					fmt.Fprintf(cfg.logWriter(), "[%s] auto-reset corrupted worktree to HEAD before retry\n", t.ID)
				}
			}
			retryCtx = BuildRetryHandoffContextWithError(wtDir, attempt, curErrCategory, t.LastError)
		}
		toolGuidance := resolveRunnerToolGuidance(registry, runnerName)
		prompt, err := plan.BuildWorkerPromptPackedWithGuidanceSnapshot(t, p.SharedContext, baselineSnapshot, baselineDir, wtDir, repoRoot, p.BaseCommit, feedback, retryCtx, toolGuidance)
		if err != nil {
			lastErr = fmt.Errorf("build prompt: %w", err)
			t.LastError = gate.TrimTailLines(lastErr.Error(), maxErrorTailLines)
			continue
		}

		if limiter != nil {
			tracker.UpdatePhase(t.ID, "queue_wait")
			waitStart := time.Now()
			if err := limiter.WaitIfRunnerCoolingDownContext(parentCtx, runnerName); err != nil {
				waitSec := time.Since(waitStart).Seconds()
				phases.QueueWait += waitSec
				tracker.RecordPhaseDuration(t.ID, "queue_wait", waitSec)
				lastErr = err
				t.LastError = gate.TrimTailLines(lastErr.Error(), maxErrorTailLines)
				break
			}
			if err := limiter.AcquireSlotForRunnerContext(parentCtx, runnerName); err != nil {
				waitSec := time.Since(waitStart).Seconds()
				phases.QueueWait += waitSec
				tracker.RecordPhaseDuration(t.ID, "queue_wait", waitSec)
				lastErr = err
				t.LastError = gate.TrimTailLines(lastErr.Error(), maxErrorTailLines)
				break
			}
			waitSec := time.Since(waitStart).Seconds()
			phases.QueueWait += waitSec
			tracker.RecordPhaseDuration(t.ID, "queue_wait", waitSec)
		}

		taskTimeout, timeoutErr := plan.ResolveTaskTimeout(t.Timeout, cfg.Timeout)
		if timeoutErr != nil {
			if limiter != nil {
				limiter.ReleaseSlotForRunner(runnerName)
			}
			lastErr = timeoutErr
			t.LastError = gate.TrimTailLines(lastErr.Error(), maxErrorTailLines)
			break
		}
		fmt.Fprintf(cfg.logWriter(), "[%s] attempt %d/%d (runner=%s, model=%s, thinking=%s)\n", t.ID, attempt, plan.MaxAttempts, runnerName, worker.DisplayModel(model), thinking)
		tracker.MarkRunningWithMeta(t.ID, attempt, thinking, runnerName, model)
		ctx, cancel := context.WithTimeout(parentCtx, taskTimeout)
		var (
			workerOut    string
			attemptUsage worker.UsageMetrics
			runErr       error
		)
		workerStart := time.Now()
		var lastMilestone string
		workerOut, attemptUsage, runErr = runTaskWithAdapter(ctx, registry, runnerName, worker.RunRequest{
			TaskID:           t.ID,
			WorkDir:          wtDir,
			Model:            model,
			Thinking:         thinking,
			Prompt:           prompt,
			LogPath:          filepath.Join(repoRoot, ".agents", "logs", fmt.Sprintf("%s.log", t.ID)),
			Timeout:          taskTimeout,
			IdleTimeout:      cfg.IdleTimeout,
			Sandbox:          cfg.Sandbox,
			Env:              env,
			ExcludeRules:     p.ExcludeRules,
			ForceInlineRules: p.ForceInlineRules,
			Attempt:          attempt,
			MaxAttempts:      plan.MaxAttempts,
			OnProgress: func(milestone string) {
				if !strings.EqualFold(cfg.Events, ui.EventFormatJSON) && milestone != "" && milestone != lastMilestone {
					lastMilestone = milestone
					if line := ui.FormatMilestoneLine(t.ID, milestone); line != "" {
						fmt.Fprintln(cfg.logWriter(), line)
					}
				}
				tracker.UpdateMilestone(t.ID, milestone)
			},
		})
		workerSec := time.Since(workerStart).Seconds()
		phases.Worker += workerSec
		tracker.RecordPhaseDuration(t.ID, "worker", workerSec)
		cancel()
		if limiter != nil {
			limiter.ReleaseSlotForRunner(runnerName)
		}
		totalUsage.Add(attemptUsage)
		if attemptUsage.HasData() {
			tracker.UpdateUsage(t.ID, &totalUsage)
		}

		if runErr != nil {
			if parentCtx.Err() != nil {
				t.Attempts--
				return nil, t, totalUsage, phases, parentCtx.Err()
			}
			if worker.IsRateLimitError(workerOut, runErr) {
				tracker.EmitRateLimited(t.ID, attempt, runErr.Error())
				if rateLimitRunner != runnerName {
					rateLimitRunner = runnerName
					rateLimitStreak = 0
				}
				rateLimitStreak++
				backoff := worker.RateLimitBaseBackoff
				if limiter != nil {
					backoff, _ = limiter.RecordRunnerRateLimit(runnerName)
				}
				nextStep := rateLimitEscalationStep + 1
				nextRunner, _ := resolveRateLimitEscalationTarget(p, t, cfg, nextStep)
				if rateLimitStreak >= rateLimitThreshold && !strings.EqualFold(nextRunner, runnerName) && attempt < plan.MaxAttempts {
					rateLimitEscalationStep = nextStep
					fmt.Fprintf(cfg.logWriter(), "[%s] %s hit %d consecutive 429s (threshold %d); escalating to fallback runner %s\n", t.ID, runnerName, rateLimitStreak, rateLimitThreshold, nextRunner)
					lastErr = fmt.Errorf("%s rate limit (429): %w\n%s", runnerName, runErr, gate.TrimTailLines(workerOut, maxErrorTailLines))
					t.LastError = gate.TrimTailLines(lastErr.Error(), maxErrorTailLines)
					continue
				}
				if rateLimitRetries < worker.MaxRateLimitRetries {
					rateLimitRetries++
					attempt--
					t.Attempts--
					fmt.Fprintf(cfg.logWriter(), "[%s] rate limit (429) detected; backing off %s before retry (%d/%d)\n", t.ID, backoff.Round(time.Millisecond), rateLimitRetries, worker.MaxRateLimitRetries)
					select {
					case <-parentCtx.Done():
						return nil, t, totalUsage, phases, parentCtx.Err()
					case <-time.After(backoff):
					}
					continue
				}
			} else {
				rateLimitStreak = 0
			}
			if errors.Is(runErr, worker.ErrScopeExpansion) {
				lastErr = fmt.Errorf("%w: %s", worker.ErrScopeExpansion, gate.TrimTailLines(workerOut, maxErrorTailLines))
				t.LastError = gate.TrimTailLines(lastErr.Error(), maxErrorTailLines)
				break
			}
			if reason, nonRetryable := worker.IsNonRetryableError(workerOut, runErr); nonRetryable {
				nextRunner, _ := plan.ResolveRunnerAndModelForAttempt(p, t, cfg.Runner, attempt+1, true)
				if attempt >= plan.MaxAttempts || strings.EqualFold(nextRunner, runnerName) {
					lastErr = fmt.Errorf("%s non-retryable failure (%s): %w\n%s", runnerName, reason, runErr, gate.TrimTailLines(workerOut, maxErrorTailLines))
					t.LastError = gate.TrimTailLines(lastErr.Error(), maxErrorTailLines)
					break
				}
				fmt.Fprintf(cfg.logWriter(), "[%s] %s hit non-retryable error (%s); escalating to fallback runner %s\n", t.ID, runnerName, reason, nextRunner)
			}
			tailOut := gate.TrimTailLines(workerOut, maxErrorTailLines)
			if errors.Is(runErr, context.DeadlineExceeded) || worker.ClassifyFailureReason(runErr.Error()) == "timeout" {
				lastErr = fmt.Errorf("%s timeout (%s): %w\n%s", runnerName, taskTimeout, runErr, tailOut)
				t.LastError = fmt.Sprintf("%s timeout (%s): %v\n%s", runnerName, taskTimeout, runErr, tailOut)
			} else {
				lastErr = fmt.Errorf("%s invocation failed: %w\n%s", runnerName, runErr, tailOut)
				t.LastError = fmt.Sprintf("%s invocation failed: %v\n%s", runnerName, runErr, tailOut)
			}
			continue
		}
		if limiter != nil {
			limiter.RecordRunnerSuccess(runnerName)
		}
		rateLimitStreak = 0

		auditorRunner := plan.ResolveAuditorRunner(p, cfg.Runner)
		tracker.UpdatePhase(t.ID, "gate")
		gateStart := time.Now()
		changed, gateErr := gate.RunDeterministicGateWithRunnerAndWriter(parentCtx, wtDir, t, p.AuditorModel, registry, auditorRunner, cfg.logWriter())
		gateSec := time.Since(gateStart).Seconds()
		phases.Gate += gateSec
		tracker.RecordPhaseDuration(t.ID, "gate", gateSec)
		if gateErr != nil {
			if parentCtx.Err() != nil {
				return nil, t, totalUsage, phases, parentCtx.Err()
			}
			lastErr = gateErr
			t.LastError = gate.TrimTailLines(gateErr.Error(), maxErrorTailLines)
			if attempt < plan.MaxAttempts && strings.Contains(gateErr.Error(), "out-of-scope or forbidden files modified") {
				if cleaned, cleanErr := vcs.CleanupOutOfScopeFiles(wtDir, t.WritableFiles); cleanErr == nil && len(cleaned) > 0 {
					fmt.Fprintf(cfg.logWriter(), "[%s] cleaned out-of-scope files before retry: %s\n", t.ID, strings.Join(cleaned, ", "))
				}
			}
			continue
		}

		return changed, t, totalUsage, phases, nil
	}

	return nil, t, totalUsage, phases, lastErr
}

func runTaskWithAdapter(ctx context.Context, registry *worker.Registry, runnerName string, req worker.RunRequest) (string, worker.UsageMetrics, error) {
	if registry == nil {
		registry = worker.NewRegistry()
	}
	adapter, err := registry.Get(runnerName)
	if err != nil {
		return "", worker.UsageMetrics{}, err
	}
	res, runErr := adapter.Run(ctx, req)
	out := res.AssistantText
	if out == "" {
		out = res.RawOutput
	}
	return out, res.Usage, runErr
}

func resolveRunnerToolGuidance(registry *worker.Registry, runnerName string) string {
	if registry == nil {
		registry = worker.NewRegistry()
	}
	adapter, err := registry.Get(runnerName)
	if err != nil {
		return ""
	}
	if p, ok := adapter.(worker.ToolGuidanceProvider); ok {
		return strings.TrimSpace(p.ToolGuidance())
	}
	return ""
}

func markPlanDirty(saver *plan.PlanSaver, planPath string, p *plan.Plan) error {
	if saver != nil {
		return saver.MarkDirty(p)
	}
	return plan.SavePlan(planPath, p)
}

func flushPlanSave(saver *plan.PlanSaver, planPath string, p *plan.Plan) error {
	if saver != nil {
		return saver.Flush(p)
	}
	return plan.SavePlan(planPath, p)
}

func markTasksInProgress(planPath string, p *plan.Plan, mu *sync.Mutex, indices []int) []plan.Task {
	return markTasksInProgressWithSaver(planPath, p, mu, indices, nil)
}

func markTasksInProgressWithSaver(planPath string, p *plan.Plan, mu *sync.Mutex, indices []int, saver *plan.PlanSaver) []plan.Task {
	if len(indices) == 0 {
		return nil
	}
	snapshots := make([]plan.Task, len(indices))
	mu.Lock()
	for i, idx := range indices {
		// Preserve pre-start status (e.g., GATE_PASSED, INTEGRATE_FAILED) in the returned snapshot
		// so PrepareWorktree and executeTaskWithRetriesPhases can resume existing worktree commits.
		snapshots[i] = p.Tasks[idx]
		p.Tasks[idx].Status = plan.StatusInProgress
	}
	_ = markPlanDirty(saver, planPath, p)
	mu.Unlock()
	return snapshots
}

func prepareTaskWorktree(prewarmer *worktreePrewarmer, snap plan.Task, tracker *ui.StatusTracker) (string, float64, error) {
	if tracker != nil {
		tracker.UpdatePhase(snap.ID, "worktree_setup")
	}
	setupStart := time.Now()
	dir, err := prewarmer.TakeOrPrepare(snap)
	setupSec := time.Since(setupStart).Seconds()
	if tracker != nil {
		tracker.RecordPhaseDuration(snap.ID, "worktree_setup", setupSec)
	}
	return dir, setupSec, err
}

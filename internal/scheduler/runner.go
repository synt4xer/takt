package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	Feedback           string
	CommitMsg          string
	Sandbox            bool
	Runner             string
	Events             string
	RateLimitThreshold int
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
		changed, err := gate.RunDeterministicGateWithRunner(parentCtx, wtDir, t, p.AuditorModel, registry, auditorRunner)
		gateSec := time.Since(gateStart).Seconds()
		phases.Gate += gateSec
		tracker.RecordPhaseDuration(t.ID, "gate", gateSec)
		if err != nil {
			t.LastError = gate.TrimTailLines(err.Error(), maxErrorTailLines)
		}
		return changed, t, totalUsage, phases, err
	}

	env := worker.SanitizeWorkerEnv(os.Environ(), p.ExcludeRules, p.ForceInlineRules)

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
		_ = markPlanDirty(saver, planPath, p)
		planMu.Unlock()

		var retryCtx string
		baselineDir := wtDir
		if attempt >= 2 {
			retryCtx = BuildRetryHandoffContextWithError(wtDir, attempt, curErrCategory, t.LastError)
			if strings.TrimSpace(repoRoot) != "" {
				baselineDir = repoRoot
			}
		}
		prompt, err := plan.BuildWorkerPromptPacked(t, p.SharedContext, baselineDir, wtDir, repoRoot, p.BaseCommit, feedback, retryCtx)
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
		fmt.Printf("[%s] attempt %d/%d (runner=%s, model=%s, thinking=%s)\n", t.ID, attempt, plan.MaxAttempts, runnerName, model, thinking)
		tracker.MarkRunning(t.ID, attempt, thinking)
		ctx, cancel := context.WithTimeout(parentCtx, taskTimeout)
		var (
			workerOut    string
			attemptUsage worker.UsageMetrics
			runErr       error
		)
		workerStart := time.Now()
		var lastMilestone string
		workerOut, attemptUsage, runErr = runTaskWithAdapter(ctx, registry, runnerName, worker.RunRequest{
			TaskID:      t.ID,
			WorkDir:     wtDir,
			Model:       model,
			Thinking:    thinking,
			Prompt:      prompt,
			LogPath:     filepath.Join(repoRoot, ".agents", "logs", fmt.Sprintf("%s.log", t.ID)),
			Timeout:     taskTimeout,
			IdleTimeout: cfg.IdleTimeout,
			Sandbox:     cfg.Sandbox,
			Env:         env,
			Attempt:     attempt,
			MaxAttempts: plan.MaxAttempts,
			OnProgress: func(milestone string) {
				if !strings.EqualFold(cfg.Events, ui.EventFormatJSON) && milestone != "" && milestone != lastMilestone {
					lastMilestone = milestone
					if line := ui.FormatMilestoneLine(t.ID, milestone); line != "" {
						fmt.Println(line)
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

		if runErr != nil {
			if parentCtx.Err() != nil {
				t.Attempts--
				return nil, t, totalUsage, phases, parentCtx.Err()
			}
			if worker.IsRateLimitError(workerOut, runErr) {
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
					fmt.Printf("[%s] %s hit %d consecutive 429s (threshold %d); escalating to fallback runner %s\n", t.ID, runnerName, rateLimitStreak, rateLimitThreshold, nextRunner)
					lastErr = fmt.Errorf("%s rate limit (429): %w\n%s", runnerName, runErr, gate.TrimTailLines(workerOut, maxErrorTailLines))
					t.LastError = gate.TrimTailLines(lastErr.Error(), maxErrorTailLines)
					continue
				}
				if rateLimitRetries < worker.MaxRateLimitRetries {
					rateLimitRetries++
					attempt--
					t.Attempts--
					fmt.Printf("[%s] rate limit (429) detected; backing off %s before retry (%d/%d)\n", t.ID, backoff.Round(time.Millisecond), rateLimitRetries, worker.MaxRateLimitRetries)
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
				fmt.Printf("[%s] %s hit non-retryable error (%s); escalating to fallback runner %s\n", t.ID, runnerName, reason, nextRunner)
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
		changed, gateErr := gate.RunDeterministicGateWithRunner(parentCtx, wtDir, t, p.AuditorModel, registry, auditorRunner)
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
					fmt.Printf("[%s] cleaned out-of-scope files before retry: %s\n", t.ID, strings.Join(cleaned, ", "))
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

// RunDAG executes all pending tasks in p using critical-path DAG scheduling, late worktree
// materialization, and asynchronous wave_checks.
func RunDAG(
	ctx context.Context,
	repoRoot string,
	cfg RunConfig,
	p *plan.Plan,
	feedbackText string,
	statsByID map[string]telemetry.TaskExecStats,
	tracker *ui.StatusTracker,
	runID string,
	registry *worker.Registry,
) error {
	fmt.Println("==> Running DAG scheduler")
	dagCtx, cancelDAG := context.WithCancel(ctx)
	defer cancelDAG()

	var planMu sync.Mutex
	var wtMu sync.Mutex
	var cleanWg sync.WaitGroup
	defer cleanWg.Wait()
	saver := plan.NewPlanSaver(cfg.PlanPath, 150*time.Millisecond)
	defer func() { _ = saver.Close(nil) }()
	prewarmer := newWorktreePrewarmer(repoRoot, p, cfg, &wtMu)
	prewarmer.ctx = dagCtx
	defer prewarmer.CleanupUnused(&cleanWg)
	limiter := worker.NewRateLimiter(cfg.Concurrency)

	type dagResult struct {
		idx          int
		wtDir        string
		wtHead       string
		commitErr    error
		changedFiles []string
		updatedTask  plan.Task
		usage        worker.UsageMetrics
		phases       telemetry.PhaseDurations
		duration     time.Duration
		err          error
	}

	doneCh := make(chan dagResult, len(p.Tasks))
	running := make(map[int]bool)
	integrateFailedInRun := make(map[string]bool)
	checkedWaves := make(map[int]bool)
	waveCheckCh := make(map[int]chan error)
	waveCheckDone := make(map[int]bool)
	waveChanged := make(map[int][]string)
	var waveCheckWg sync.WaitGroup
	waveErrCh := make(chan string, len(p.Tasks)+1)
	var dagErrors []string
	var totalUsage worker.UsageMetrics

	waveDoneCount := make(map[int]int)
	waveTotalCount := make(map[int]int)
	for _, t := range p.Tasks {
		waveTotalCount[t.Wave]++
		if t.Status == plan.StatusDone {
			waveDoneCount[t.Wave]++
		}
	}
	for w, total := range waveTotalCount {
		if waveDoneCount[w] == total {
			checkedWaves[w] = true
		}
	}

	onClean := func(id string) {
		if runID != "" {
			telemetry.ArchiveTaskLogs(repoRoot, runID, id)
		}
		telemetry.CleanTaskLogs(repoRoot, id)
	}

	schedTasks := plan.SynthesizeWaveDependencies(p.Tasks)
	critDepth, fanOut := ComputeDAGPriorityScores(schedTasks)

	for {
		if dagCtx.Err() == nil {
			planMu.Lock()
			for i := range schedTasks {
				schedTasks[i].Status = p.Tasks[i].Status
				schedTasks[i].WritableFiles = p.Tasks[i].WritableFiles
			}
			planMu.Unlock()
			runningByID := make(map[string]bool, len(running)+len(integrateFailedInRun))
			for idx := range running {
				runningByID[schedTasks[idx].ID] = true
			}
			for id := range integrateFailedInRun {
				runningByID[id] = true
			}
			ready := SelectReadyDAGTasksWithScores(schedTasks, runningByID, cfg.Concurrency, critDepth, fanOut, func(selected []plan.Task, cand plan.Task) bool {
				return !plan.OverlapsAnyTask(cand, selected)
			})
			var startIndices []int
			waveCheckFailed := false
			for _, idx := range ready {
				if dagCtx.Err() != nil || len(running)+len(startIndices) >= cfg.Concurrency {
					break
				}
				candWave := schedTasks[idx].Wave
				for w, ch := range waveCheckCh {
					if w >= candWave || waveCheckDone[w] {
						continue
					}
					select {
					case wErr := <-ch:
						waveCheckDone[w] = true
						if wErr != nil {
							waveCheckFailed = true
							cancelDAG()
						}
					case <-dagCtx.Done():
						waveCheckFailed = true
					}
					if waveCheckFailed {
						break
					}
				}
				if waveCheckFailed {
					startIndices = nil
					break
				}
				startIndices = append(startIndices, idx)
			}
			if !waveCheckFailed && len(startIndices) > 0 {
				snapshots := markTasksInProgressWithSaver(cfg.PlanPath, p, &planMu, startIndices, saver)
				for i, idx := range startIndices {
					taskSnapshot := snapshots[i]
					running[idx] = true
					fmt.Printf("[START] %s (wave %d)\n", taskSnapshot.ID, taskSnapshot.Wave)
					tracker.MarkStarted(taskSnapshot.ID, taskSnapshot.Wave)
					go func(taskIdx int, snap plan.Task) {
						taskStart := time.Now()
						var phases telemetry.PhaseDurations
						dir, setupSec, prepErr := prepareTaskWorktree(prewarmer, snap, tracker)
						phases.WorktreeSetup += setupSec
						if prepErr != nil {
							doneCh <- dagResult{
								idx:         taskIdx,
								updatedTask: snap,
								phases:      phases,
								duration:    time.Since(taskStart),
								err:         fmt.Errorf("prepare worktree: %w", prepErr),
							}
							return
						}
						changed, updated, usage, execPhases, execErr := executeTaskWithRetriesPhases(
							dagCtx,
							repoRoot,
							dir,
							p,
							snap,
							cfg,
							feedbackText,
							&planMu,
							cfg.PlanPath,
							taskIdx,
							limiter,
							tracker,
							registry,
							saver,
						)
						phases.Add(execPhases)
						var wtHead string
						var commitErr error
						if execErr == nil {
							tracker.UpdatePhase(updated.ID, "integrate")
							intStart := time.Now()
							if err := plan.ValidateCommitMessage(updated.CommitMessage); err != nil {
								commitErr = fmt.Errorf("invalid commit_message: %w", err)
							} else {
								wtHead, commitErr = vcs.CommitWorktree(repoRoot, dir, updated.ID, updated.CommitMessage, changed)
							}
							intSec := time.Since(intStart).Seconds()
							phases.Integrate += intSec
							tracker.RecordPhaseDuration(updated.ID, "integrate", intSec)
						}
						doneCh <- dagResult{
							idx:          taskIdx,
							wtDir:        dir,
							wtHead:       wtHead,
							commitErr:    commitErr,
							changedFiles: changed,
							updatedTask:  updated,
							usage:        usage,
							phases:       phases,
							duration:     time.Since(taskStart),
							err:          execErr,
						}
					}(idx, taskSnapshot)
				}
				prewarmer.PrewarmCandidates(schedTasks, running, cfg.Concurrency)
			}
		}

		if len(running) == 0 {
			break
		}

		res := <-doneCh
		delete(running, res.idx)
		totalUsage.Add(res.usage)

		planMu.Lock()
		p.Tasks[res.idx] = res.updatedTask
		t := p.Tasks[res.idx]
		statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage, Phases: res.phases}
		if ctx.Err() != nil {
			planMu.Unlock()
			continue
		}
		if res.err != nil {
			p.Tasks[res.idx].Status = plan.StatusBlocked
			p.Tasks[res.idx].LastError = gate.TrimTailLines(res.err.Error(), maxErrorTailLines)
			telemetry.RecordTaskTelemetry(p, res.idx, res.duration, res.usage)
			_ = flushPlanSave(saver, cfg.PlanPath, p)
			updatedBlocked := p.Tasks[res.idx]
			planMu.Unlock()
			_ = telemetry.AppendRunLedgerWithPhases(repoRoot, runID, updatedBlocked, res.duration, res.phases, res.usage)
			telemetry.RecordTaskHistoryWithPhases(repoRoot, runID, updatedBlocked, res.duration, res.phases, res.usage, res.err.Error())
			tracker.MarkFinished(t.ID, plan.StatusBlocked)
			fmt.Printf("[BLOCKED] %s: %v\n", t.ID, res.err)
			dagErrors = append(dagErrors, fmt.Sprintf("%s: %v", t.ID, res.err))
			continue
		}
		p.Tasks[res.idx].Status = plan.StatusGatePassed
		p.Tasks[res.idx].LastError = ""
		planMu.Unlock()

		var hash string
		var intErr error
		intStart := time.Now()
		if res.commitErr != nil {
			intErr = res.commitErr
		} else {
			hash, intErr = vcs.MergeWorktreeWithResolver(repoRoot, t.ID, res.wtHead, func(conflictFiles []string) error {
				fmt.Printf("[%s] merge conflict in %s; invoking semantic conflict resolver\n", t.ID, strings.Join(conflictFiles, ", "))
				return ResolveMergeConflicts(ctx, repoRoot, p, t, cfg, registry, conflictFiles)
			})
		}
		res.phases.Integrate += time.Since(intStart).Seconds()
		if intErr != nil {
			integrateFailedInRun[t.ID] = true
			planMu.Lock()
			p.Tasks[res.idx].Status = plan.StatusIntegrateFailed
			p.Tasks[res.idx].LastError = gate.TrimTailLines(intErr.Error(), maxErrorTailLines)
			telemetry.RecordTaskTelemetry(p, res.idx, res.duration, res.usage)
			statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage, Phases: res.phases}
			_ = flushPlanSave(saver, cfg.PlanPath, p)
			updatedIntFailed := p.Tasks[res.idx]
			planMu.Unlock()
			_ = telemetry.AppendRunLedgerWithPhases(repoRoot, runID, updatedIntFailed, res.duration, res.phases, res.usage)
			tracker.MarkFinished(t.ID, plan.StatusIntegrateFailed)
			fmt.Printf("[INTEGRATE_FAILED] %s: %v\n", t.ID, intErr)
			dagErrors = append(dagErrors, fmt.Sprintf("%s integrate: %v", t.ID, intErr))
			continue
		}

		planMu.Lock()
		p.Tasks[res.idx].Status = plan.StatusDone
		p.Tasks[res.idx].CommitHash = hash
		p.Tasks[res.idx].LastError = ""
		telemetry.RecordTaskTelemetry(p, res.idx, res.duration, res.usage)
		statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage, CommitHash: hash, Phases: res.phases}
		if err := flushPlanSave(saver, cfg.PlanPath, p); err != nil {
			planMu.Unlock()
			return err
		}
		updatedDoneTask := p.Tasks[res.idx]
		planMu.Unlock()

		cleanWg.Add(1)
		go func(taskID string) {
			defer cleanWg.Done()
			cleanErr := vcs.CleanWorktreeWithLock(repoRoot, taskID, &wtMu, nil)
			if cleanErr != nil {
				fmt.Fprintf(os.Stderr, "[%s] warning: async worktree cleanup: %v\n", taskID, cleanErr)
			}
			if onClean != nil {
				onClean(taskID)
			}
		}(t.ID)
		_ = telemetry.AppendRunLedgerWithPhases(repoRoot, runID, updatedDoneTask, res.duration, res.phases, res.usage)
		telemetry.RecordTaskHistoryWithPhases(repoRoot, runID, updatedDoneTask, res.duration, res.phases, res.usage, "")
		tracker.MarkFinished(t.ID, plan.StatusDone)

		if err := telemetry.AppendReviewEntry(cfg.ReviewPath, updatedDoneTask, t.CommitMessage, hash, res.changedFiles, res.usage); err != nil {
			return err
		}
		if s := res.usage.Summary(); s != "" {
			fmt.Printf("[DONE] %s (%s) [%s]\n", t.ID, hash, s)
		} else {
			fmt.Printf("[DONE] %s (%s)\n", t.ID, hash)
		}

		waveChanged[t.Wave] = append(waveChanged[t.Wave], res.changedFiles...)

		if len(p.WaveChecks) > 0 && !checkedWaves[t.Wave] && plan.IsWaveComplete(p.Tasks, t.Wave) {
			checkedWaves[t.Wave] = true
			var waveTasks []plan.Task
			for _, candidate := range p.Tasks {
				if candidate.Wave == t.Wave {
					waveTasks = append(waveTasks, candidate)
				}
			}
			changedSnap := append([]string(nil), waveChanged[t.Wave]...)
			waveNum := t.Wave
			waveMarker := vcs.CurrentHead(repoRoot)
			waveCheckWg.Add(1)
			ch := make(chan error, 1)
			waveCheckCh[waveNum] = ch
			go func() {
				defer waveCheckWg.Done()
				err := gate.RunWaveChecks(dagCtx, repoRoot, waveNum, p.WaveChecks, waveTasks, changedSnap)
				if err != nil {
					if waveMarker != "" {
						waveErrCh <- fmt.Sprintf("%v (bisect marker HEAD=%s)", err, waveMarker)
					} else {
						waveErrCh <- err.Error()
					}
					cancelDAG()
				}
				ch <- err
				close(ch)
			}()
		}
	}

	waveCheckWg.Wait()
	close(waveErrCh)
	for wErr := range waveErrCh {
		dagErrors = append(dagErrors, wErr)
	}

	if err := ctx.Err(); err != nil {
		plan.ResetInProgressTasksWithSaver(cfg.PlanPath, p, &planMu, saver)
		fmt.Fprintf(os.Stderr, "\n[SHUTDOWN] Interrupted; reset IN_PROGRESS tasks to TODO in %s\n", cfg.PlanPath)
		return fmt.Errorf("interrupted: %w", err)
	}

	if s := totalUsage.Summary(); s != "" {
		fmt.Printf("==> DAG batch telemetry: %s\n", s)
	}

	if len(dagErrors) > 0 {
		return fmt.Errorf("DAG execution failed:\n%s", strings.Join(dagErrors, "\n"))
	}
	for _, t := range p.Tasks {
		if t.Status != plan.StatusDone {
			return fmt.Errorf("DAG execution incomplete: task %s has status %s (check upstream dependencies)", t.ID, t.Status)
		}
	}
	return nil
}

// RunSingleTask executes and integrates a single targeted task ID (cfg.TaskID).
func RunSingleTask(
	ctx context.Context,
	repoRoot string,
	cfg RunConfig,
	p *plan.Plan,
	feedbackText string,
	statsByID map[string]telemetry.TaskExecStats,
	tracker *ui.StatusTracker,
	runID string,
	registry *worker.Registry,
) error {
	waves, err := plan.SelectWaves(p.Tasks, cfg.TaskID)
	if err != nil {
		return err
	}

	var planMu sync.Mutex
	saver := plan.NewPlanSaver(cfg.PlanPath, 150*time.Millisecond)
	defer func() { _ = saver.Close(nil) }()
	limiter := worker.NewRateLimiter(cfg.Concurrency)
	onClean := func(id string) {
		if runID != "" {
			telemetry.ArchiveTaskLogs(repoRoot, runID, id)
		}
		telemetry.CleanTaskLogs(repoRoot, id)
	}

	for _, waveNum := range waves.Order {
		if err := ctx.Err(); err != nil {
			plan.ResetInProgressTasksWithSaver(cfg.PlanPath, p, &planMu, saver)
			fmt.Fprintf(os.Stderr, "\n[SHUTDOWN] Interrupted; reset IN_PROGRESS tasks to TODO in %s\n", cfg.PlanPath)
			return fmt.Errorf("interrupted: %w", err)
		}

		indices := waves.ByWave[waveNum]
		waveTasks := make([]plan.Task, len(indices))
		for i, idx := range indices {
			waveTasks[i] = p.Tasks[idx]
		}
		if err := plan.AssertDisjointWritableFiles(waveTasks); err != nil {
			return fmt.Errorf("wave %d: %w", waveNum, err)
		}

		fmt.Printf("==> Wave %d (%d task(s))\n", waveNum, len(indices))

		worktreeDirs := make(map[string]string, len(indices))
		setupDurByID := make(map[string]float64, len(indices))
		for _, idx := range indices {
			t := p.Tasks[idx]
			copies := make([]string, 0, len(p.WorktreeCopies)+len(t.WorktreeCopies))
			copies = append(copies, p.WorktreeCopies...)
			copies = append(copies, t.WorktreeCopies...)
			setupStart := time.Now()
			wtDir, err := vcs.PrepareWorktree(repoRoot, vcs.WorktreeOptions{
				Context:          ctx,
				TaskID:           t.ID,
				TaskStatus:       t.Status,
				NeedsNodeModules: plan.NeedsNodeModules(t),
				WorktreeCopies:   copies,
				SetupCmd:         p.WorktreeSetupCmd,
				SkipWorker:       cfg.SkipWorker,
				Sandbox:          cfg.Sandbox,
				ExcludeRules:     p.ExcludeRules,
				ForceInlineRules: p.ForceInlineRules,
			})
			setupDurByID[t.ID] = time.Since(setupStart).Seconds()
			if err != nil {
				return fmt.Errorf("prepare worktree %s: %w", t.ID, err)
			}
			worktreeDirs[t.ID] = wtDir
		}

		type workerResult struct {
			idx          int
			changedFiles []string
			usage        worker.UsageMetrics
			phases       telemetry.PhaseDurations
			duration     time.Duration
			err          error
		}

		sem := make(chan struct{}, cfg.Concurrency)
		var wg sync.WaitGroup
		results := make([]workerResult, len(indices))

		for i, idx := range indices {
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			go func(pos, taskIdx int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				planMu.Lock()
				taskSnapshot := p.Tasks[taskIdx]
				p.Tasks[taskIdx].Status = plan.StatusInProgress
				_ = markPlanDirty(saver, cfg.PlanPath, p)
				planMu.Unlock()

				tracker.MarkStarted(taskSnapshot.ID, taskSnapshot.Wave)
				wtDir := worktreeDirs[taskSnapshot.ID]
				taskStart := time.Now()
				changed, updatedTask, usage, phases, execErr := executeTaskWithRetriesPhases(
					ctx,
					repoRoot,
					wtDir,
					p,
					taskSnapshot,
					cfg,
					feedbackText,
					&planMu,
					cfg.PlanPath,
					taskIdx,
					limiter,
					tracker,
					registry,
					saver,
				)
				phases.WorktreeSetup += setupDurByID[taskSnapshot.ID]
				results[pos] = workerResult{
					idx:          taskIdx,
					changedFiles: changed,
					usage:        usage,
					phases:       phases,
					duration:     time.Since(taskStart),
					err:          execErr,
				}
				planMu.Lock()
				p.Tasks[taskIdx] = updatedTask
				_ = markPlanDirty(saver, cfg.PlanPath, p)
				planMu.Unlock()
			}(i, idx)
		}
		wg.Wait()

		if err := ctx.Err(); err != nil {
			for _, res := range results {
				if res.duration > 0 || res.usage.HasData() {
					t := p.Tasks[res.idx]
					statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage}
				}
			}
			plan.ResetInProgressTasksWithSaver(cfg.PlanPath, p, &planMu, saver)
			fmt.Fprintf(os.Stderr, "\n[SHUTDOWN] Interrupted; reset IN_PROGRESS tasks to TODO in %s\n", cfg.PlanPath)
			return fmt.Errorf("interrupted: %w", err)
		}

		var waveErrors []string
		var waveUsage worker.UsageMetrics
		var waveChanged []string
		for _, res := range results {
			waveUsage.Add(res.usage)
			waveChanged = append(waveChanged, res.changedFiles...)
			t := p.Tasks[res.idx]
			statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage, Phases: res.phases}
			if res.err != nil {
				p.Tasks[res.idx].Status = plan.StatusBlocked
				p.Tasks[res.idx].LastError = gate.TrimTailLines(res.err.Error(), maxErrorTailLines)
				telemetry.RecordTaskTelemetry(p, res.idx, res.duration, res.usage)
				if err := flushPlanSave(saver, cfg.PlanPath, p); err != nil {
					return err
				}
				_ = telemetry.AppendRunLedgerWithPhases(repoRoot, runID, p.Tasks[res.idx], res.duration, res.phases, res.usage)
				telemetry.RecordTaskHistoryWithPhases(repoRoot, runID, p.Tasks[res.idx], res.duration, res.phases, res.usage, res.err.Error())
				tracker.MarkFinished(t.ID, plan.StatusBlocked)
				waveErrors = append(waveErrors, fmt.Sprintf("%s: %v", t.ID, res.err))
				continue
			}

			planMu.Lock()
			p.Tasks[res.idx].Status = plan.StatusGatePassed
			p.Tasks[res.idx].LastError = ""
			if err := markPlanDirty(saver, cfg.PlanPath, p); err != nil {
				planMu.Unlock()
				return err
			}
			planMu.Unlock()

			commitMsg := t.CommitMessage
			if cfg.TaskID != "" && cfg.CommitMsg != "" {
				commitMsg = cfg.CommitMsg
			}
			var hash string
			var intErr error
			intStart := time.Now()
			if err := plan.ValidateCommitMessage(commitMsg); err != nil {
				intErr = fmt.Errorf("invalid commit_message: %w", err)
			} else {
				hash, intErr = vcs.IntegrateWorktree(repoRoot, worktreeDirs[t.ID], t.ID, commitMsg, res.changedFiles, onClean)
			}
			res.phases.Integrate += time.Since(intStart).Seconds()
			if intErr != nil {
				p.Tasks[res.idx].Status = plan.StatusIntegrateFailed
				p.Tasks[res.idx].LastError = gate.TrimTailLines(intErr.Error(), maxErrorTailLines)
				telemetry.RecordTaskTelemetry(p, res.idx, res.duration, res.usage)
				statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage, Phases: res.phases}
				if err := flushPlanSave(saver, cfg.PlanPath, p); err != nil {
					return err
				}
				_ = telemetry.AppendRunLedgerWithPhases(repoRoot, runID, p.Tasks[res.idx], res.duration, res.phases, res.usage)
				tracker.MarkFinished(t.ID, plan.StatusIntegrateFailed)
				waveErrors = append(waveErrors, fmt.Sprintf("%s integrate: %v", t.ID, intErr))
				continue
			}

			p.Tasks[res.idx].Status = plan.StatusDone
			p.Tasks[res.idx].CommitHash = hash
			p.Tasks[res.idx].LastError = ""
			telemetry.RecordTaskTelemetry(p, res.idx, res.duration, res.usage)
			statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage, CommitHash: hash, Phases: res.phases}
			if err := flushPlanSave(saver, cfg.PlanPath, p); err != nil {
				return err
			}
			_ = telemetry.AppendRunLedgerWithPhases(repoRoot, runID, p.Tasks[res.idx], res.duration, res.phases, res.usage)
			telemetry.RecordTaskHistoryWithPhases(repoRoot, runID, p.Tasks[res.idx], res.duration, res.phases, res.usage, "")
			tracker.MarkFinished(t.ID, plan.StatusDone)
			if err := telemetry.AppendReviewEntry(cfg.ReviewPath, p.Tasks[res.idx], commitMsg, hash, res.changedFiles, res.usage); err != nil {
				return err
			}
			if s := res.usage.Summary(); s != "" {
				fmt.Printf("[DONE] %s (%s) [%s]\n", t.ID, hash, s)
			} else {
				fmt.Printf("[DONE] %s (%s)\n", t.ID, hash)
			}
		}

		if s := waveUsage.Summary(); s != "" {
			fmt.Printf("==> Wave %d telemetry: %s\n", waveNum, s)
		}

		if len(waveErrors) > 0 {
			return fmt.Errorf("wave %d failed:\n%s", waveNum, strings.Join(waveErrors, "\n"))
		}

		if err := gate.RunWaveChecks(ctx, repoRoot, waveNum, p.WaveChecks, waveTasks, waveChanged); err != nil {
			return err
		}
	}

	return nil
}

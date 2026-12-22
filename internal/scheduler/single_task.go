package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// RunSingleTask executes a single targeted task ID (cfg.TaskID) with cross-process
// safe PLAN.json patching, scoped interrupt reset, and optional deferred integration.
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
	limiter := worker.NewRateLimiter(cfg.Concurrency)
	onClean := func(id string) {
		if runID != "" {
			telemetry.ArchiveTaskLogs(repoRoot, runID, id)
		}
		telemetry.CleanTaskLogs(repoRoot, id)
	}
	patchTask := func(taskID string, mutate func(t *plan.Task)) error {
		return plan.PatchTaskStatusWithLock(cfg.PlanPath, repoRoot, taskID, mutate)
	}
	resetInterrupted := func() {
		if err := plan.ResetTaskInProgress(cfg.PlanPath, repoRoot, cfg.TaskID); err != nil {
			fmt.Fprintf(os.Stderr, "\n[SHUTDOWN] failed to reset %s: %v\n", cfg.TaskID, err)
			return
		}
		fmt.Fprintf(os.Stderr, "\n[SHUTDOWN] Interrupted; reset task %s to TODO in %s\n", cfg.TaskID, cfg.PlanPath)
	}

	for _, waveNum := range waves.Order {
		if err := ctx.Err(); err != nil {
			resetInterrupted()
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

		fmt.Fprintf(cfg.logWriter(), "==> Wave %d (%d task(s))\n", waveNum, len(indices))

		worktreeDirs := make(map[string]string, len(indices))
		setupDurByID := make(map[string]float64, len(indices))
		for _, idx := range indices {
			t := p.Tasks[idx]
			copies := make([]string, 0, len(p.WorktreeCopies)+len(t.WorktreeCopies))
			copies = append(copies, p.WorktreeCopies...)
			copies = append(copies, t.WorktreeCopies...)
			setupStart := time.Now()
			var wtDir string
			prepErr := vcs.WithStateLock(repoRoot, vcs.DefaultStateLockTimeout, func() error {
				var innerErr error
				wtDir, innerErr = vcs.PrepareWorktree(repoRoot, vcs.WorktreeOptions{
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
				return innerErr
			})
			setupDurByID[t.ID] = time.Since(setupStart).Seconds()
			if prepErr != nil {
				return fmt.Errorf("prepare worktree %s: %w", t.ID, prepErr)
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

		results := make([]workerResult, len(indices))
		for pos, taskIdx := range indices {
			if ctx.Err() != nil {
				break
			}
			planMu.Lock()
			taskSnapshot := p.Tasks[taskIdx]
			p.Tasks[taskIdx].Status = plan.StatusInProgress
			planMu.Unlock()
			_ = patchTask(taskSnapshot.ID, func(task *plan.Task) {
				task.Status = plan.StatusInProgress
			})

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
				nil,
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
			planMu.Unlock()
			_ = patchTask(updatedTask.ID, func(task *plan.Task) {
				task.Attempts = updatedTask.Attempts
				task.LastError = updatedTask.LastError
			})
		}

		if err := ctx.Err(); err != nil {
			for _, res := range results {
				if res.duration > 0 || res.usage.HasData() {
					t := p.Tasks[res.idx]
					statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage}
				}
			}
			resetInterrupted()
			return fmt.Errorf("interrupted: %w", err)
		}

		var waveUsage worker.UsageMetrics
		for _, res := range results {
			waveUsage.Add(res.usage)
			t := p.Tasks[res.idx]
			statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage, Phases: res.phases}
			if res.err != nil {
				tailErr := gate.TrimTailLines(res.err.Error(), maxErrorTailLines)
				needFile := ""
				sentinel := ErrTaskBlocked
				if errors.Is(res.err, worker.ErrScopeExpansion) {
					needFile = ExtractScopeRequest(res.err.Error())
					sentinel = ErrScopeExpansionRequired
				}
				p.Tasks[res.idx].Status = plan.StatusBlocked
				p.Tasks[res.idx].LastError = tailErr
				telemetry.RecordTaskTelemetry(p, res.idx, res.duration, res.usage)
				if err := patchTask(t.ID, func(task *plan.Task) {
					task.Status = plan.StatusBlocked
					task.LastError = tailErr
					task.Attempts = p.Tasks[res.idx].Attempts
					task.DurationSec = p.Tasks[res.idx].DurationSec
					task.Usage = p.Tasks[res.idx].Usage
				}); err != nil {
					return err
				}
				_ = telemetry.AppendRunLedgerWithPhases(repoRoot, runID, p.Tasks[res.idx], res.duration, res.phases, res.usage)
				telemetry.RecordTaskHistoryWithPlanAndPhases(repoRoot, runID, p, cfg.Runner, p.Tasks[res.idx], res.duration, res.phases, res.usage, res.err.Error())
				tracker.MarkFinishedWithDetail(t.ID, plan.StatusBlocked, "", tailErr, needFile)
				return fmt.Errorf("%w: %s: %v", sentinel, t.ID, res.err)
			}

			commitMsg := t.CommitMessage
			if cfg.TaskID != "" && cfg.CommitMsg != "" {
				commitMsg = cfg.CommitMsg
			}
			if err := plan.ValidateCommitMessage(commitMsg); err != nil {
				tailErr := gate.TrimTailLines(err.Error(), maxErrorTailLines)
				p.Tasks[res.idx].Status = plan.StatusIntegrateFailed
				p.Tasks[res.idx].LastError = tailErr
				_ = patchTask(t.ID, func(task *plan.Task) {
					task.Status = plan.StatusIntegrateFailed
					task.LastError = tailErr
				})
				tracker.MarkFinishedWithDetail(t.ID, plan.StatusIntegrateFailed, "", tailErr, "")
				return fmt.Errorf("%w: %s invalid commit_message: %v", ErrIntegrateFailed, t.ID, err)
			}

			if cfg.NoIntegrate {
				wtHead, commitErr := vcs.CommitWorktree(repoRoot, worktreeDirs[t.ID], t.ID, commitMsg, res.changedFiles)
				if commitErr != nil {
					tailErr := gate.TrimTailLines(commitErr.Error(), maxErrorTailLines)
					p.Tasks[res.idx].Status = plan.StatusIntegrateFailed
					p.Tasks[res.idx].LastError = tailErr
					_ = patchTask(t.ID, func(task *plan.Task) {
						task.Status = plan.StatusIntegrateFailed
						task.LastError = tailErr
					})
					tracker.MarkFinishedWithDetail(t.ID, plan.StatusIntegrateFailed, "", tailErr, "")
					return fmt.Errorf("%w: %s commit worktree: %v", ErrIntegrateFailed, t.ID, commitErr)
				}
				p.Tasks[res.idx].Status = plan.StatusGatePassed
				p.Tasks[res.idx].LastError = ""
				telemetry.RecordTaskTelemetry(p, res.idx, res.duration, res.usage)
				statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage, CommitHash: wtHead, Phases: res.phases}
				if err := patchTask(t.ID, func(task *plan.Task) {
					task.Status = plan.StatusGatePassed
					task.LastError = ""
					task.Attempts = p.Tasks[res.idx].Attempts
					task.DurationSec = p.Tasks[res.idx].DurationSec
					task.Usage = p.Tasks[res.idx].Usage
				}); err != nil {
					return err
				}
				_ = telemetry.AppendRunLedgerWithPhases(repoRoot, runID, p.Tasks[res.idx], res.duration, res.phases, res.usage)
				telemetry.RecordTaskHistoryWithPlanAndPhases(repoRoot, runID, p, cfg.Runner, p.Tasks[res.idx], res.duration, res.phases, res.usage, "")
				tracker.MarkFinishedWithDetail(t.ID, plan.StatusGatePassed, wtHead, "", "")
				fmt.Fprintf(cfg.logWriter(), "[GATE_PASSED] %s (%s; integrate deferred)\n", t.ID, shortSHA(wtHead))
				continue
			}

			tracker.UpdatePhase(t.ID, "integrate")
			var hash string
			intStart := time.Now()
			intErr := vcs.WithStateLock(repoRoot, vcs.DefaultStateLockTimeout, func() error {
				var innerErr error
				hash, innerErr = vcs.IntegrateWorktree(repoRoot, worktreeDirs[t.ID], t.ID, commitMsg, res.changedFiles, onClean)
				if innerErr != nil {
					return innerErr
				}
				return telemetry.AppendReviewEntry(cfg.ReviewPath, p.Tasks[res.idx], commitMsg, hash, res.changedFiles, res.usage)
			})
			res.phases.Integrate += time.Since(intStart).Seconds()
			if intErr != nil {
				tailErr := gate.TrimTailLines(intErr.Error(), maxErrorTailLines)
				p.Tasks[res.idx].Status = plan.StatusIntegrateFailed
				p.Tasks[res.idx].LastError = tailErr
				telemetry.RecordTaskTelemetry(p, res.idx, res.duration, res.usage)
				statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage, Phases: res.phases}
				_ = patchTask(t.ID, func(task *plan.Task) {
					task.Status = plan.StatusIntegrateFailed
					task.LastError = tailErr
					task.Attempts = p.Tasks[res.idx].Attempts
					task.DurationSec = p.Tasks[res.idx].DurationSec
					task.Usage = p.Tasks[res.idx].Usage
				})
				_ = telemetry.AppendRunLedgerWithPhases(repoRoot, runID, p.Tasks[res.idx], res.duration, res.phases, res.usage)
				tracker.MarkFinishedWithDetail(t.ID, plan.StatusIntegrateFailed, "", tailErr, "")
				return fmt.Errorf("%w: %s integrate: %v", ErrIntegrateFailed, t.ID, intErr)
			}

			p.Tasks[res.idx].Status = plan.StatusDone
			p.Tasks[res.idx].CommitHash = hash
			p.Tasks[res.idx].LastError = ""
			telemetry.RecordTaskTelemetry(p, res.idx, res.duration, res.usage)
			statsByID[t.ID] = telemetry.TaskExecStats{Duration: res.duration, Usage: res.usage, CommitHash: hash, Phases: res.phases}
			if err := patchTask(t.ID, func(task *plan.Task) {
				task.Status = plan.StatusDone
				task.CommitHash = hash
				task.LastError = ""
				task.Attempts = p.Tasks[res.idx].Attempts
				task.DurationSec = p.Tasks[res.idx].DurationSec
				task.Usage = p.Tasks[res.idx].Usage
			}); err != nil {
				return err
			}
			_ = telemetry.AppendRunLedgerWithPhases(repoRoot, runID, p.Tasks[res.idx], res.duration, res.phases, res.usage)
			telemetry.RecordTaskHistoryWithPlanAndPhases(repoRoot, runID, p, cfg.Runner, p.Tasks[res.idx], res.duration, res.phases, res.usage, "")
			tracker.MarkFinishedWithDetail(t.ID, plan.StatusDone, hash, "", "")
			if s := res.usage.Summary(); s != "" {
				fmt.Fprintf(cfg.logWriter(), "[DONE] %s (%s) [%s]\n", t.ID, hash, s)
			} else {
				fmt.Fprintf(cfg.logWriter(), "[DONE] %s (%s)\n", t.ID, hash)
			}
		}

		if s := waveUsage.Summary(); s != "" {
			fmt.Fprintf(cfg.logWriter(), "==> Wave %d telemetry: %s\n", waveNum, s)
		}
		if !cfg.NoIntegrate && len(p.WaveChecks) > 0 {
			if err := gate.RunWaveChecksWithWriter(ctx, repoRoot, waveNum, p.WaveChecks, waveTasks, nil, cfg.logWriter()); err != nil {
				if tracker != nil {
					tracker.EmitWaveCheck(waveNum, "wave_checks", false, err.Error())
				}
				return err
			}
			if tracker != nil {
				tracker.EmitWaveCheck(waveNum, "wave_checks", true, "")
			}
		}
	}

	return nil
}

// IntegrateTask merges an already committed GATE_PASSED or INTEGRATE_FAILED task worktree
// onto the repository's current HEAD under the state lock, cleans up the worktree, and updates PLAN.json.
func IntegrateTask(
	ctx context.Context,
	repoRoot string,
	planPath string,
	reviewPath string,
	taskID string,
	commitMsgOverride string,
	runID string,
	tracker *ui.StatusTracker,
) (string, error) {
	if err := vcs.ValidateTaskID(taskID); err != nil {
		return "", err
	}
	unlockTask, err := vcs.AcquireTaskLock(repoRoot, taskID)
	if err != nil {
		return "", err
	}
	defer unlockTask()

	p, err := plan.LoadPlanForRepo(repoRoot, planPath)
	if err != nil {
		return "", err
	}
	idx := -1
	for i := range p.Tasks {
		if p.Tasks[i].ID == taskID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return "", fmt.Errorf("task %q not found in %s", taskID, planPath)
	}
	t := p.Tasks[idx]
	if t.Status != plan.StatusGatePassed && t.Status != plan.StatusIntegrateFailed {
		return "", fmt.Errorf("%w: task %s has status %s (expected GATE_PASSED or INTEGRATE_FAILED)", ErrIntegrateFailed, taskID, t.Status)
	}

	wtDir := filepath.Join(repoRoot, ".worktrees", taskID)
	if !vcs.HasUnintegratedWorktreeCommit(repoRoot, taskID) {
		return "", fmt.Errorf("%w: task %s has no unintegrated commit on wt/%s", ErrIntegrateFailed, taskID, taskID)
	}
	commitMsg := strings.TrimSpace(commitMsgOverride)
	if commitMsg == "" {
		commitMsg = t.CommitMessage
	}
	if err := plan.ValidateCommitMessage(commitMsg); err != nil {
		return "", fmt.Errorf("%w: %s invalid commit_message: %v", ErrIntegrateFailed, taskID, err)
	}
	onClean := func(id string) {
		if runID != "" {
			telemetry.ArchiveTaskLogs(repoRoot, runID, id)
		}
		telemetry.CleanTaskLogs(repoRoot, id)
	}

	tracker.UpdatePhase(taskID, "integrate")
	var hash string
	intErr := vcs.WithStateLock(repoRoot, vcs.DefaultStateLockTimeout, func() error {
		wtHead, err := vcs.GitOutput(wtDir, "rev-parse", "HEAD")
		if err != nil {
			wtHead, err = vcs.GitOutput(repoRoot, "rev-parse", "wt/"+taskID)
			if err != nil {
				return fmt.Errorf("resolve wt/%s HEAD: %w", taskID, err)
			}
		}
		wtHead = strings.TrimSpace(wtHead)
		merged, err := vcs.MergeWorktree(repoRoot, taskID, wtHead)
		if err != nil {
			return err
		}
		if err := vcs.CleanWorktree(repoRoot, taskID, onClean); err != nil {
			return fmt.Errorf("cleanup worktree: %w", err)
		}
		hash = merged
		return telemetry.AppendReviewEntry(reviewPath, t, commitMsg, hash, t.WritableFiles, worker.UsageMetrics{})
	})
	if intErr != nil {
		tailErr := gate.TrimTailLines(intErr.Error(), maxErrorTailLines)
		_ = plan.PatchTaskStatusWithLock(planPath, repoRoot, taskID, func(task *plan.Task) {
			task.Status = plan.StatusIntegrateFailed
			task.LastError = tailErr
		})
		tracker.MarkFinishedWithDetail(taskID, plan.StatusIntegrateFailed, "", tailErr, "")
		return "", fmt.Errorf("%w: %s: %v", ErrIntegrateFailed, taskID, intErr)
	}

	if err := plan.PatchTaskStatusWithLock(planPath, repoRoot, taskID, func(task *plan.Task) {
		task.Status = plan.StatusDone
		task.CommitHash = hash
		task.LastError = ""
	}); err != nil {
		return hash, err
	}
	tracker.MarkFinishedWithDetail(taskID, plan.StatusDone, hash, "", "")
	return hash, nil
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

package scheduler

import (
	"context"
	"fmt"
	"os"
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

		fmt.Fprintf(cfg.logWriter(), "==> Wave %d (%d task(s))\n", waveNum, len(indices))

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
				fmt.Fprintf(cfg.logWriter(), "[DONE] %s (%s) [%s]\n", t.ID, hash, s)
			} else {
				fmt.Fprintf(cfg.logWriter(), "[DONE] %s (%s)\n", t.ID, hash)
			}
		}

		if s := waveUsage.Summary(); s != "" {
			fmt.Fprintf(cfg.logWriter(), "==> Wave %d telemetry: %s\n", waveNum, s)
		}

		if len(waveErrors) > 0 {
			return fmt.Errorf("wave %d failed:\n%s", waveNum, strings.Join(waveErrors, "\n"))
		}

		if err := gate.RunWaveChecksWithWriter(ctx, repoRoot, waveNum, p.WaveChecks, waveTasks, waveChanged, cfg.logWriter()); err != nil {
			return err
		}
	}

	return nil
}

package scheduler

import (
	"context"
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
	fmt.Fprintln(cfg.logWriter(), "==> Running DAG scheduler")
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
	poller := newControlPoller(repoRoot)
	cstate := &controlState{}
	budget := newTokenBudget(resolveMaxTokens(ctx, cfg))
	// Seed the budget with tokens already spent in earlier RunDAG calls of this
	// run (statsByID is carried across calls), so MaxTokens is cumulative for
	// the whole run rather than per invocation.
	for _, st := range statsByID {
		budget.add(st.Usage)
	}
	budgetExceeded := false
	pollControls := func() {
		cmds, err := poller.Poll()
		if err != nil || len(cmds) == 0 {
			return
		}
		planMu.Lock()
		changed := applyControlCommands(p, cmds, running, cstate)
		if changed {
			_ = saver.MarkDirty(p)
		}
		planMu.Unlock()
	}
	pollInterval := controlPollInterval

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
	packageP75 := loadHistoricalPackageDurations(repoRoot)

	for {
		pollControls()
		if budget.exhausted() {
			budgetExceeded = true
		}
		if dagCtx.Err() == nil && !budgetExceeded {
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
			var runningTasks []plan.Task
			for _, t := range schedTasks {
				if runningByID[t.ID] {
					runningTasks = append(runningTasks, t)
				}
			}
			ready := SelectReadyDAGTasksWithScores(schedTasks, runningByID, cfg.Concurrency, critDepth, fanOut, func(selected []plan.Task, cand plan.Task) bool {
				return !plan.OverlapsAnyTask(cand, runningTasks) && !plan.OverlapsAnyTask(cand, selected)
			}, packageP75)
			if cstate.isPaused() || budgetExceeded {
				ready = nil
			}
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
					fmt.Fprintf(cfg.logWriter(), "[START] %s (wave %d)\n", taskSnapshot.ID, taskSnapshot.Wave)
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
			if budgetExceeded {
				break
			}
			if cstate.isPaused() {
				select {
				case <-ctx.Done():
					break
				case <-time.After(pollInterval):
				}
				if ctx.Err() != nil {
					break
				}
				continue
			}
			break
		}

		var res dagResult
		select {
		case r := <-doneCh:
			res = r
		case <-time.After(pollInterval):
			pollControls()
			continue
		case <-ctx.Done():
			pollControls()
			// Drain a pending result if one is ready, then loop (which re-enters
			// the cancelled-context branch). Sleep briefly so a cancelled ctx
			// with a still-running worker does not spin.
			select {
			case r := <-doneCh:
				res = r
			default:
				time.Sleep(pollInterval)
				continue
			}
		}
		delete(running, res.idx)
		totalUsage.Add(res.usage)
		budget.add(res.usage)
		if budget.exhausted() {
			budgetExceeded = true
		}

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
			telemetry.RecordTaskHistoryWithPlanAndPhases(repoRoot, runID, p, cfg.Runner, updatedBlocked, res.duration, res.phases, res.usage, res.err.Error())
			tracker.MarkFinishedWithDetail(t.ID, plan.StatusBlocked, "", p.Tasks[res.idx].LastError, ExtractScopeRequest(res.err.Error()))
			fmt.Fprintf(cfg.logWriter(), "[BLOCKED] %s: %v\n", t.ID, res.err)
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
				fmt.Fprintf(cfg.logWriter(), "[%s] merge conflict in %s; invoking semantic conflict resolver\n", t.ID, strings.Join(conflictFiles, ", "))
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
			tracker.MarkFinishedWithDetail(t.ID, plan.StatusIntegrateFailed, "", p.Tasks[res.idx].LastError, "")
			fmt.Fprintf(cfg.logWriter(), "[INTEGRATE_FAILED] %s: %v\n", t.ID, intErr)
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
		telemetry.RecordTaskHistoryWithPlanAndPhases(repoRoot, runID, p, cfg.Runner, updatedDoneTask, res.duration, res.phases, res.usage, "")
		tracker.MarkFinishedWithDetail(t.ID, plan.StatusDone, hash, "", "")

		if err := telemetry.AppendReviewEntry(cfg.ReviewPath, updatedDoneTask, t.CommitMessage, hash, res.changedFiles, res.usage); err != nil {
			return err
		}
		if s := res.usage.Summary(); s != "" {
			fmt.Fprintf(cfg.logWriter(), "[DONE] %s (%s) [%s]\n", t.ID, hash, s)
		} else {
			fmt.Fprintf(cfg.logWriter(), "[DONE] %s (%s)\n", t.ID, hash)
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
				err := gate.RunWaveChecksWithWriter(dagCtx, repoRoot, waveNum, p.WaveChecks, waveTasks, changedSnap, cfg.logWriter())
				if err != nil {
					tracker.EmitWaveCheck(waveNum, "wave_checks", false, err.Error())
					if waveMarker != "" {
						waveErrCh <- fmt.Sprintf("%v (bisect marker HEAD=%s)", err, waveMarker)
					} else {
						waveErrCh <- err.Error()
					}
					cancelDAG()
				} else {
					tracker.EmitWaveCheck(waveNum, "wave_checks", true, "")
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
		fmt.Fprintf(cfg.logWriter(), "==> DAG batch telemetry: %s\n", s)
	}

	if len(dagErrors) > 0 {
		return fmt.Errorf("DAG execution failed:\n%s", strings.Join(dagErrors, "\n"))
	}
	if budgetExceeded {
		return errMaxTokens(budget.limit, budget.Used())
	}
	for _, t := range p.Tasks {
		if t.Status != plan.StatusDone {
			return fmt.Errorf("DAG execution incomplete: task %s has status %s (check upstream dependencies)", t.ID, t.Status)
		}
	}
	return nil
}

func loadHistoricalPackageDurations(repoRoot string) map[string]float64 {
	if strings.TrimSpace(repoRoot) == "" {
		return nil
	}
	records, err := telemetry.LoadHistory(filepath.Join(repoRoot, ".agents", "history.jsonl"))
	if err != nil || len(records) == 0 {
		return nil
	}
	return telemetry.BuildPackageDurationMap(records)
}

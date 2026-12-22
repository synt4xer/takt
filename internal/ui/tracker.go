package ui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/synt4xer/takt/internal/worker"
)

const statusFlushDebounce = 150 * time.Millisecond

// StatusTracker maintains an atomic JSON snapshot of live task progress.
type StatusTracker struct {
	mu            sync.Mutex
	path          string
	taskStateDir  string
	runID         string
	mode          string
	paused        bool
	featureBranch string
	startedAt     string
	order         []string
	tasks         map[string]TaskLiveStatus
	maxAttempts   int
	emitter       *EventEmitter
	flushTimer    *time.Timer
	flushGen      uint64
	dirty         bool
	closed        bool
}

// TaskInit describes a task's initial status for StatusTracker.
type TaskInit struct {
	ID       string
	Wave     int
	Status   string
	Attempts int
	Thinking string
}

// NewStatusTracker initializes a StatusTracker and writes the initial snapshot to statusPath.
func NewStatusTracker(statusPath, featureBranch string, tasks []TaskInit, maxAttempts int) *StatusTracker {
	return NewStatusTrackerWithEvents(statusPath, featureBranch, tasks, maxAttempts, nil)
}

// NewStatusTrackerWithEvents initializes a StatusTracker with an optional EventEmitter.
// It returns nil only when both statusPath is empty and emitter is nil.
func NewStatusTrackerWithEvents(statusPath, featureBranch string, tasks []TaskInit, maxAttempts int, emitter *EventEmitter) *StatusTracker {
	if statusPath == "" && emitter == nil {
		return nil
	}
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if statusPath != "" {
		_ = os.MkdirAll(filepath.Dir(statusPath), 0o755)
	}
	st := &StatusTracker{
		path:          statusPath,
		featureBranch: featureBranch,
		startedAt:     now,
		order:         make([]string, 0, len(tasks)),
		tasks:         make(map[string]TaskLiveStatus, len(tasks)),
		maxAttempts:   maxAttempts,
		emitter:       emitter,
	}
	for _, t := range tasks {
		st.order = append(st.order, t.ID)
		st.tasks[t.ID] = TaskLiveStatus{
			ID:          t.ID,
			Wave:        t.Wave,
			Status:      t.Status,
			Attempt:     t.Attempts,
			MaxAttempts: maxAttempts,
			Thinking:    t.Thinking,
			UpdatedAt:   now,
		}
	}
	st.mu.Lock()
	st.flushLocked(now)
	st.mu.Unlock()
	return st
}

// SetRunMeta attaches run_id, execution mode, and optional per-task state directory.
func (st *StatusTracker) SetRunMeta(runID, mode, taskStateDir string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	st.runID = runID
	st.mode = mode
	st.taskStateDir = taskStateDir
	if taskStateDir != "" {
		_ = os.MkdirAll(taskStateDir, 0o755)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, id := range st.order {
		cur := st.tasks[id]
		cur.RunID = runID
		cur.PID = os.Getpid()
		st.tasks[id] = cur
	}
	st.flushNowLocked(now)
	st.mu.Unlock()
}

// MarkRunStarted emits a run_started event.
func (st *StatusTracker) MarkRunStarted(activeWorkers int) {
	if st == nil {
		return
	}
	st.mu.Lock()
	emitter := st.emitter
	runID := st.runID
	st.mu.Unlock()
	if emitter != nil {
		emitter.Emit(ProgressEvent{
			RunID:         runID,
			Type:          EventRunStarted,
			Status:        "RUNNING",
			ActiveWorkers: activeWorkers,
		})
	}
}

// MarkRunFinished emits a run_finished event with final status and optional error.
func (st *StatusTracker) MarkRunFinished(status, errMsg string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	emitter := st.emitter
	runID := st.runID
	st.mu.Unlock()
	if emitter != nil {
		emitter.Emit(ProgressEvent{
			RunID:  runID,
			Type:   EventRunFinished,
			Status: status,
			Error:  errMsg,
		})
	}
}

// SetPaused updates paused state in live status and emits paused/resumed events on change.
func (st *StatusTracker) SetPaused(paused bool) {
	if st == nil {
		return
	}
	st.mu.Lock()
	if st.paused == paused {
		st.mu.Unlock()
		return
	}
	st.paused = paused
	now := time.Now().UTC().Format(time.RFC3339)
	st.flushNowLocked(now)
	emitter := st.emitter
	runID := st.runID
	st.mu.Unlock()

	if emitter != nil {
		evType := EventResumed
		if paused {
			evType = EventPaused
		}
		emitter.Emit(ProgressEvent{
			RunID:     runID,
			Timestamp: now,
			Type:      evType,
		})
	}
}

// MarkStarted records that task id has started in the given wave and emits a start event.
func (st *StatusTracker) MarkStarted(id string, wave int) {
	if st == nil {
		return
	}
	st.mu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.ensureTaskLocked(id)
	if wave > 0 {
		cur.Wave = wave
	}
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.flushNowLocked(now)
	emitter := st.emitter
	st.mu.Unlock()

	if emitter != nil {
		emitter.Emit(ProgressEvent{
			Timestamp: now,
			Type:      EventTaskStarted,
			TaskID:    id,
			Wave:      cur.Wave,
		})
	}
}

// MarkRunning updates task id as IN_PROGRESS with the given attempt and thinking level.
func (st *StatusTracker) MarkRunning(id string, attempt int, thinking string) {
	st.MarkRunningWithMeta(id, attempt, thinking, "", "")
}

// MarkRunningWithMeta updates task id as IN_PROGRESS including runner and model metadata.
func (st *StatusTracker) MarkRunningWithMeta(id string, attempt int, thinking, runner, model string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.ensureTaskLocked(id)
	cur.Status = "IN_PROGRESS"
	cur.Phase = "worker"
	cur.Attempt = attempt
	if cur.MaxAttempts == 0 {
		cur.MaxAttempts = st.maxAttempts
	}
	cur.Thinking = thinking
	if runner != "" {
		cur.Runner = runner
	}
	if model != "" {
		cur.Model = model
	}
	if cur.StartedAt == "" {
		cur.StartedAt = now
	}
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.flushNowLocked(now)
	emitter := st.emitter
	st.mu.Unlock()

	if emitter != nil {
		emitter.Emit(ProgressEvent{
			Timestamp:   now,
			Type:        EventTaskAttempt,
			TaskID:      id,
			Wave:        cur.Wave,
			Status:      cur.Status,
			Attempt:     cur.Attempt,
			MaxAttempts: cur.MaxAttempts,
			Thinking:    cur.Thinking,
			Runner:      cur.Runner,
			Model:       cur.Model,
		})
	}
}

// UpdatePhase records the active execution phase for task id and emits a task_phase event when changed.
func (st *StatusTracker) UpdatePhase(id, phase string) {
	if st == nil || phase == "" {
		return
	}
	st.mu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.ensureTaskLocked(id)
	changed := cur.Phase != phase
	cur.Phase = phase
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.scheduleFlushLocked(now)
	emitter := st.emitter
	st.mu.Unlock()

	if emitter != nil && changed {
		emitter.Emit(ProgressEvent{
			Timestamp: now,
			Type:      EventTaskPhase,
			TaskID:    id,
			Wave:      cur.Wave,
			Status:    cur.Status,
			Phase:     phase,
			Attempt:   cur.Attempt,
		})
	}
}

// RecordPhaseDuration adds elapsed seconds to a task's phase breakdown.
func (st *StatusTracker) RecordPhaseDuration(id, phase string, seconds float64) {
	if st == nil || phase == "" || seconds <= 0 {
		return
	}
	st.mu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.ensureTaskLocked(id)
	if cur.PhaseElapsed == nil {
		cur.PhaseElapsed = make(map[string]float64)
	}
	cur.PhaseElapsed[phase] += seconds
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.scheduleFlushLocked(now)
	st.mu.Unlock()
}

// UpdateMilestone records the latest milestone for task id.
func (st *StatusTracker) UpdateMilestone(id, milestone string) {
	if st == nil || milestone == "" {
		return
	}
	st.mu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.ensureTaskLocked(id)
	changed := cur.LastMilestone != milestone
	cur.LastMilestone = milestone
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.scheduleFlushLocked(now)
	emitter := st.emitter
	st.mu.Unlock()

	if emitter != nil && changed {
		emitter.Emit(ProgressEvent{
			Timestamp: now,
			Type:      EventTaskMilestone,
			TaskID:    id,
			Wave:      cur.Wave,
			Milestone: milestone,
		})
	}
}

// MarkFinished updates task id to its terminal or intermediate status.
func (st *StatusTracker) MarkFinished(id, status string) {
	st.MarkFinishedWithDetail(id, status, "", "", "")
}

// MarkFinishedWithDetail records terminal/intermediate status with commit, error, and scope request details.
func (st *StatusTracker) MarkFinishedWithDetail(id, status, commitHash, errMsg, needFile string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.ensureTaskLocked(id)
	cur.Status = status
	if commitHash != "" {
		cur.CommitHash = commitHash
	}
	cur.LastError = errMsg
	cur.NeedFile = needFile
	cur.UpdatedAt = now
	var dur float64
	if cur.StartedAt != "" {
		if s, err1 := time.Parse(time.RFC3339, cur.StartedAt); err1 == nil {
			if e, err2 := time.Parse(time.RFC3339, now); err2 == nil && !e.Before(s) {
				dur = e.Sub(s).Seconds()
			}
		}
	}
	st.tasks[id] = cur
	st.flushNowLocked(now)
	emitter := st.emitter
	st.mu.Unlock()

	if emitter != nil {
		emitter.Emit(ProgressEvent{
			Timestamp:   now,
			Type:        EventTaskFinished,
			TaskID:      id,
			Wave:        cur.Wave,
			Status:      status,
			Attempt:     cur.Attempt,
			Runner:      cur.Runner,
			Model:       cur.Model,
			CommitHash:  commitHash,
			Error:       errMsg,
			NeedFile:    needFile,
			DurationSec: dur,
			Usage:       cur.Usage,
		})
	}
}

// EmitRateLimited emits a task_rate_limited event when a worker hits provider rate limits.
func (st *StatusTracker) EmitRateLimited(id string, attempt int, msg string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	cur := st.tasks[id]
	emitter := st.emitter
	st.mu.Unlock()
	if emitter != nil {
		emitter.Emit(ProgressEvent{
			Type:    EventTaskRateLimited,
			TaskID:  id,
			Wave:    cur.Wave,
			Attempt: attempt,
			Error:   msg,
		})
	}
}

// EmitWaveCheck emits a wave_check event for a wave verification command.
func (st *StatusTracker) EmitWaveCheck(wave int, check string, passed bool, errMsg string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	emitter := st.emitter
	st.mu.Unlock()
	if emitter != nil {
		p := passed
		emitter.Emit(ProgressEvent{
			Type:   EventWaveCheck,
			Wave:   wave,
			Check:  check,
			Passed: &p,
			Error:  errMsg,
		})
	}
}

// EmitFinalCheck emits a final_check event for a final verification command.
func (st *StatusTracker) EmitFinalCheck(check string, passed bool, errMsg string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	emitter := st.emitter
	st.mu.Unlock()
	if emitter != nil {
		p := passed
		emitter.Emit(ProgressEvent{
			Type:   EventFinalCheck,
			Check:  check,
			Passed: &p,
			Error:  errMsg,
		})
	}
}

// UpdateUsage records the latest usage metrics for task id.
func (st *StatusTracker) UpdateUsage(id string, usage *worker.UsageMetrics) {
	if st == nil {
		return
	}
	st.mu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.ensureTaskLocked(id)
	if usage == nil {
		cur.Usage = nil
	} else {
		copied := *usage
		cur.Usage = &copied
	}
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.scheduleFlushLocked(now)
	st.mu.Unlock()
}

// Snapshot returns the current in-memory LiveStatus copy.
func (st *StatusTracker) Snapshot() LiveStatus {
	if st == nil {
		return LiveStatus{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.buildSnapshotLocked(time.Now().UTC().Format(time.RFC3339))
}

// Flush writes any pending debounced snapshot to disk immediately.
func (st *StatusTracker) Flush() {
	if st == nil {
		return
	}
	st.mu.Lock()
	st.flushGen++
	if st.flushTimer != nil {
		st.flushTimer.Stop()
		st.flushTimer = nil
	}
	st.dirty = false
	st.flushLocked(time.Now().UTC().Format(time.RFC3339))
	st.mu.Unlock()
}

// Close cancels pending debounce timers and flushes any remaining updates.
func (st *StatusTracker) Close() {
	if st == nil {
		return
	}
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.closed = true
	st.flushGen++
	if st.flushTimer != nil {
		st.flushTimer.Stop()
		st.flushTimer = nil
	}
	if st.dirty {
		st.dirty = false
		st.flushLocked(time.Now().UTC().Format(time.RFC3339))
	}
	st.mu.Unlock()
}

func (st *StatusTracker) ensureTaskLocked(id string) TaskLiveStatus {
	cur, ok := st.tasks[id]
	if !ok {
		st.order = append(st.order, id)
		cur = TaskLiveStatus{
			ID:          id,
			RunID:       st.runID,
			PID:         os.Getpid(),
			MaxAttempts: st.maxAttempts,
		}
	}
	cur.ID = id
	if cur.RunID == "" && st.runID != "" {
		cur.RunID = st.runID
	}
	if cur.PID == 0 {
		cur.PID = os.Getpid()
	}
	return cur
}

func (st *StatusTracker) scheduleFlushLocked(now string) {
	if (st.path == "" && st.taskStateDir == "") || st.closed {
		return
	}
	st.dirty = true
	if st.flushTimer != nil {
		return
	}
	st.flushGen++
	gen := st.flushGen
	st.flushTimer = time.AfterFunc(statusFlushDebounce, func() {
		st.onFlushTimer(gen)
	})
}

func (st *StatusTracker) onFlushTimer(gen uint64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || gen != st.flushGen || !st.dirty {
		return
	}
	st.flushTimer = nil
	st.dirty = false
	st.flushLocked(time.Now().UTC().Format(time.RFC3339))
}

func (st *StatusTracker) flushNowLocked(now string) {
	st.flushGen++
	if st.flushTimer != nil {
		st.flushTimer.Stop()
		st.flushTimer = nil
	}
	st.dirty = false
	st.flushLocked(now)
}

func (st *StatusTracker) buildSnapshotLocked(now string) LiveStatus {
	snapshot := LiveStatus{
		RunID:         st.runID,
		PID:           os.Getpid(),
		Mode:          st.mode,
		Paused:        st.paused,
		FeatureBranch: st.featureBranch,
		StartedAt:     st.startedAt,
		UpdatedAt:     now,
		Tasks:         make([]TaskLiveStatus, 0, len(st.order)),
	}
	phaseTotals := make(map[string]float64)
	active := 0
	for _, id := range st.order {
		if t, ok := st.tasks[id]; ok {
			snapshot.Tasks = append(snapshot.Tasks, t)
			if t.Status == "IN_PROGRESS" {
				active++
			}
			for ph, sec := range t.PhaseElapsed {
				phaseTotals[ph] += sec
			}
		}
	}
	snapshot.ActiveWorkers = active
	snapshot.Bottleneck = ComputePhaseBottleneck(phaseTotals)
	return snapshot
}

func (st *StatusTracker) flushLocked(now string) {
	if st.path != "" {
		snapshot := st.buildSnapshotLocked(now)
		writeAtomicJSON(st.path, snapshot)
	}
	if st.taskStateDir != "" {
		for _, id := range st.order {
			if t, ok := st.tasks[id]; ok {
				writeAtomicJSON(filepath.Join(st.taskStateDir, id+".json"), t)
			}
		}
	}
}

func writeAtomicJSON(path string, v any) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

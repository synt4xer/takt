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

// NewStatusTrackerWithEvents initializes a StatusTracker with an optional stdout EventEmitter.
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

// MarkStarted records that task id has started in the given wave and emits a start event.
func (st *StatusTracker) MarkStarted(id string, wave int) {
	if st == nil {
		return
	}
	st.mu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.tasks[id]
	cur.ID = id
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
			Type:      "task_started",
			TaskID:    id,
			Wave:      cur.Wave,
		})
	}
}

// MarkRunning updates task id as IN_PROGRESS with the given attempt and thinking level.
func (st *StatusTracker) MarkRunning(id string, attempt int, thinking string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.tasks[id]
	cur.ID = id
	cur.Status = "IN_PROGRESS"
	cur.Phase = "worker"
	cur.Attempt = attempt
	if cur.MaxAttempts == 0 {
		cur.MaxAttempts = st.maxAttempts
	}
	cur.Thinking = thinking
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
			Type:        "task_attempt",
			TaskID:      id,
			Wave:        cur.Wave,
			Status:      cur.Status,
			Attempt:     cur.Attempt,
			MaxAttempts: cur.MaxAttempts,
			Thinking:    cur.Thinking,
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
	cur := st.tasks[id]
	changed := cur.Phase != phase
	cur.ID = id
	cur.Phase = phase
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.scheduleFlushLocked(now)
	emitter := st.emitter
	st.mu.Unlock()

	if emitter != nil && changed {
		emitter.Emit(ProgressEvent{
			Timestamp: now,
			Type:      "task_phase",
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
	cur := st.tasks[id]
	cur.ID = id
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
	cur := st.tasks[id]
	changed := cur.LastMilestone != milestone
	cur.ID = id
	cur.LastMilestone = milestone
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.scheduleFlushLocked(now)
	emitter := st.emitter
	st.mu.Unlock()

	if emitter != nil && changed {
		emitter.Emit(ProgressEvent{
			Timestamp: now,
			Type:      "task_milestone",
			TaskID:    id,
			Wave:      cur.Wave,
			Milestone: milestone,
		})
	}
}

// MarkFinished updates task id to its terminal or intermediate status.
func (st *StatusTracker) MarkFinished(id, status string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.tasks[id]
	cur.ID = id
	cur.Status = status
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.flushNowLocked(now)
	emitter := st.emitter
	st.mu.Unlock()

	if emitter != nil {
		emitter.Emit(ProgressEvent{
			Timestamp: now,
			Type:      "task_finished",
			TaskID:    id,
			Wave:      cur.Wave,
			Status:    status,
			Attempt:   cur.Attempt,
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
	cur := st.tasks[id]
	cur.ID = id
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

func (st *StatusTracker) scheduleFlushLocked(now string) {
	if st.path == "" || st.closed {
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

func (st *StatusTracker) flushLocked(now string) {
	if st.path == "" {
		return
	}
	snapshot := LiveStatus{
		FeatureBranch: st.featureBranch,
		StartedAt:     st.startedAt,
		UpdatedAt:     now,
		Tasks:         make([]TaskLiveStatus, 0, len(st.order)),
	}
	phaseTotals := make(map[string]float64)
	for _, id := range st.order {
		if t, ok := st.tasks[id]; ok {
			snapshot.Tasks = append(snapshot.Tasks, t)
			for ph, sec := range t.PhaseElapsed {
				phaseTotals[ph] += sec
			}
		}
	}
	snapshot.Bottleneck = ComputePhaseBottleneck(phaseTotals)
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	data = append(data, '\n')
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, st.path)
}

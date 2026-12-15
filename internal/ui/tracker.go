package ui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// StatusTracker maintains an atomic JSON snapshot of live task progress.
type StatusTracker struct {
	mu            sync.Mutex
	path          string
	featureBranch string
	startedAt     string
	order         []string
	tasks         map[string]TaskLiveStatus
	maxAttempts   int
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
	if statusPath == "" {
		return nil
	}
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	now := time.Now().UTC().Format(time.RFC3339)
	st := &StatusTracker{
		path:          statusPath,
		featureBranch: featureBranch,
		startedAt:     now,
		order:         make([]string, 0, len(tasks)),
		tasks:         make(map[string]TaskLiveStatus, len(tasks)),
		maxAttempts:   maxAttempts,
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

// MarkRunning updates task id as IN_PROGRESS with the given attempt and thinking level.
func (st *StatusTracker) MarkRunning(id string, attempt int, thinking string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.tasks[id]
	cur.ID = id
	cur.Status = "IN_PROGRESS"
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
	st.flushLocked(now)
}

// UpdateMilestone records the latest milestone for task id.
func (st *StatusTracker) UpdateMilestone(id, milestone string) {
	if st == nil || milestone == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.tasks[id]
	cur.ID = id
	cur.LastMilestone = milestone
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.flushLocked(now)
}

// MarkFinished updates task id to its terminal or intermediate status.
func (st *StatusTracker) MarkFinished(id, status string) {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	cur := st.tasks[id]
	cur.ID = id
	cur.Status = status
	cur.UpdatedAt = now
	st.tasks[id] = cur
	st.flushLocked(now)
}

func (st *StatusTracker) flushLocked(now string) {
	if st.path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(st.path), 0o755); err != nil {
		return
	}
	snapshot := LiveStatus{
		FeatureBranch: st.featureBranch,
		StartedAt:     st.startedAt,
		UpdatedAt:     now,
		Tasks:         make([]TaskLiveStatus, 0, len(st.order)),
	}
	for _, id := range st.order {
		if t, ok := st.tasks[id]; ok {
			snapshot.Tasks = append(snapshot.Tasks, t)
		}
	}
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

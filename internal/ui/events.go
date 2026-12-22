package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/synt4xer/takt/internal/worker"
)

// EventFormatText and EventFormatJSON define supported stdout progress event formats.
const (
	EventFormatText = "text"
	EventFormatJSON = "json"
)

// Canonical progress event types emitted on stdout and persisted to events.jsonl.
const (
	EventRunStarted      = "run_started"
	EventRunFinished     = "run_finished"
	EventTaskStarted     = "task_started"
	EventTaskAttempt     = "task_attempt"
	EventTaskPhase       = "task_phase"
	EventTaskMilestone   = "task_milestone"
	EventTaskRateLimited = "task_rate_limited"
	EventTaskFinished    = "task_finished"
	EventWaveCheck       = "wave_check"
	EventFinalCheck      = "final_check"
	EventPaused          = "paused"
	EventResumed         = "resumed"
)

// ProgressEvent represents a single structured task or run lifecycle event.
type ProgressEvent struct {
	Seq           uint64               `json:"seq,omitempty"`
	RunID         string               `json:"run_id,omitempty"`
	Timestamp     string               `json:"ts"`
	Type          string               `json:"type"`
	TaskID        string               `json:"task_id,omitempty"`
	Wave          int                  `json:"wave,omitempty"`
	Status        string               `json:"status,omitempty"`
	Phase         string               `json:"phase,omitempty"`
	Attempt       int                  `json:"attempt,omitempty"`
	MaxAttempts   int                  `json:"max_attempts,omitempty"`
	Thinking      string               `json:"thinking,omitempty"`
	Runner        string               `json:"runner,omitempty"`
	Model         string               `json:"model,omitempty"`
	CommitHash    string               `json:"commit_hash,omitempty"`
	Error         string               `json:"error,omitempty"`
	NeedFile      string               `json:"need_file,omitempty"`
	Milestone     string               `json:"milestone,omitempty"`
	Check         string               `json:"check,omitempty"`
	Passed        *bool                `json:"passed,omitempty"`
	ActiveWorkers int                  `json:"active_workers,omitempty"`
	DurationSec   float64              `json:"duration_sec,omitempty"`
	Usage         *worker.UsageMetrics `json:"usage,omitempty"`
}

// EventEmitter writes thread-safe, sequenced, deduplicated NDJSON events to one or more sinks.
type EventEmitter struct {
	mu            sync.Mutex
	runID         string
	seq           uint64
	seqFile       *os.File
	sinks         []io.Writer
	closers       []io.Closer
	format        string
	lastMilestone map[string]string
}

// NewEventEmitter creates an EventEmitter for format ("text" or "json").
// Returns nil if w is nil or format is not EventFormatJSON.
func NewEventEmitter(w io.Writer, format string) *EventEmitter {
	f := strings.ToLower(strings.TrimSpace(format))
	if w == nil || f != EventFormatJSON {
		return nil
	}
	return &EventEmitter{
		sinks:         []io.Writer{w},
		format:        f,
		lastMilestone: make(map[string]string),
	}
}

// NewMultiEventEmitter creates an EventEmitter writing NDJSON to stdout (when format is json)
// and appending to each non-empty file path in filePaths. Returns nil if no sinks are enabled.
func NewMultiEventEmitter(runID string, stdout io.Writer, format string, filePaths ...string) (*EventEmitter, error) {
	f := strings.ToLower(strings.TrimSpace(format))
	var sinks []io.Writer
	var closers []io.Closer
	if stdout != nil && f == EventFormatJSON {
		sinks = append(sinks, stdout)
	}
	seen := make(map[string]bool)
	var seqFile *os.File
	for _, raw := range filePaths {
		p := strings.TrimSpace(raw)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			closeAll(closers)
			return nil, fmt.Errorf("mkdir events dir %s: %w", filepath.Dir(p), err)
		}
		file, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
		if err != nil {
			closeAll(closers)
			return nil, fmt.Errorf("open events file %s: %w", p, err)
		}
		if seqFile == nil {
			seqFile = file
		}
		sinks = append(sinks, file)
		closers = append(closers, file)
	}
	if len(sinks) == 0 {
		return nil, nil
	}
	return &EventEmitter{
		runID:         runID,
		seqFile:       seqFile,
		sinks:         sinks,
		closers:       closers,
		format:        EventFormatJSON,
		lastMilestone: make(map[string]string),
	}, nil
}

// ValidateEventFormat checks whether format is empty, "text", or "json".
func ValidateEventFormat(format string) error {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", EventFormatText, EventFormatJSON:
		return nil
	default:
		return fmt.Errorf("invalid -events format %q: must be text or json", format)
	}
}

// FormatMilestoneLine formats a milestone with a [<taskID>] prefix unless already present.
func FormatMilestoneLine(taskID, milestone string) string {
	m := strings.TrimSpace(milestone)
	if m == "" {
		return ""
	}
	prefix := "[" + taskID + "]"
	if strings.HasPrefix(m, prefix) {
		return m
	}
	return prefix + " " + m
}

// SetRunID updates the run_id stamped onto subsequently emitted events.
func (e *EventEmitter) SetRunID(runID string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.runID = runID
	e.mu.Unlock()
}

// LastSeq returns the sequence number of the most recently emitted event.
func (e *EventEmitter) LastSeq() uint64 {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.seq
}

// Emit writes a ProgressEvent as a single NDJSON line to all configured sinks,
// deduplicating consecutive identical milestones per task.
func (e *EventEmitter) Emit(ev ProgressEvent) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.sinks) == 0 {
		return
	}

	if ev.Type == EventTaskMilestone {
		if ev.Milestone == "" || e.lastMilestone[ev.TaskID] == ev.Milestone {
			return
		}
		e.lastMilestone[ev.TaskID] = ev.Milestone
	}
	if e.seqFile != nil {
		if err := syscall.Flock(int(e.seqFile.Fd()), syscall.LOCK_EX); err == nil {
			defer func() { _ = syscall.Flock(int(e.seqFile.Fd()), syscall.LOCK_UN) }()
		}
		if last := readLastSeq(e.seqFile); last > e.seq {
			e.seq = last
		}
	}
	e.seq++
	ev.Seq = e.seq
	if ev.RunID == "" {
		ev.RunID = e.runID
	}
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	line := append(data, '\n')
	for _, w := range e.sinks {
		_, _ = w.Write(line)
	}
}

// Close closes any file sinks owned by this EventEmitter.
func (e *EventEmitter) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	closers := e.closers
	e.closers = nil
	e.sinks = nil
	e.seqFile = nil
	e.mu.Unlock()
	return closeAll(closers)
}

func readLastSeq(f *os.File) uint64 {
	const tailSize = 64 * 1024
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return 0
	}
	size := info.Size()
	start := int64(0)
	if size > tailSize {
		start = size - tailSize
	}
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && err != io.EOF {
		return 0
	}
	lines := strings.Split(strings.TrimSpace(string(buf[:n])), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var header struct {
			Seq uint64 `json:"seq"`
		}
		if json.Unmarshal([]byte(line), &header) == nil && header.Seq > 0 {
			return header.Seq
		}
	}
	return 0
}

func closeAll(closers []io.Closer) error {
	var firstErr error
	for _, c := range closers {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

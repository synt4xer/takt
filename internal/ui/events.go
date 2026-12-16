package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// EventFormatText and EventFormatJSON define supported stdout progress event formats.
const (
	EventFormatText = "text"
	EventFormatJSON = "json"
)

// ProgressEvent represents a single structured task lifecycle or milestone event.
type ProgressEvent struct {
	Timestamp   string  `json:"ts"`
	Type        string  `json:"type"`
	TaskID      string  `json:"task_id"`
	Wave        int     `json:"wave,omitempty"`
	Status      string  `json:"status,omitempty"`
	Phase       string  `json:"phase,omitempty"`
	Attempt     int     `json:"attempt,omitempty"`
	MaxAttempts int     `json:"max_attempts,omitempty"`
	Thinking    string  `json:"thinking,omitempty"`
	Milestone   string  `json:"milestone,omitempty"`
	DurationSec float64 `json:"duration_sec,omitempty"`
}

// EventEmitter writes thread-safe, deduplicated progress events to an output stream.
type EventEmitter struct {
	mu            sync.Mutex
	w             io.Writer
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
		w:             w,
		format:        f,
		lastMilestone: make(map[string]string),
	}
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

// Emit writes a ProgressEvent as a single NDJSON line, deduplicating consecutive
// identical milestones per task.
func (e *EventEmitter) Emit(ev ProgressEvent) {
	if e == nil || e.w == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if ev.Type == "task_milestone" {
		if ev.Milestone == "" || e.lastMilestone[ev.TaskID] == ev.Milestone {
			return
		}
		e.lastMilestone[ev.TaskID] = ev.Milestone
	}
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	_, _ = e.w.Write(append(data, '\n'))
}

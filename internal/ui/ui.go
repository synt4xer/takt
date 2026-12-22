package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/synt4xer/takt/internal/worker"
)

// TaskLiveStatus captures per-task status for .agents/status.json, per-run task files, and -watch TUI.
type TaskLiveStatus struct {
	ID            string               `json:"id"`
	RunID         string               `json:"run_id,omitempty"`
	PID           int                  `json:"pid,omitempty"`
	Wave          int                  `json:"wave"`
	Status        string               `json:"status"`
	Phase         string               `json:"phase,omitempty"`
	Attempt       int                  `json:"attempt"`
	MaxAttempts   int                  `json:"max_attempts"`
	Thinking      string               `json:"thinking,omitempty"`
	Runner        string               `json:"runner,omitempty"`
	Model         string               `json:"model,omitempty"`
	CommitHash    string               `json:"commit_hash,omitempty"`
	LastError     string               `json:"last_error,omitempty"`
	NeedFile      string               `json:"need_file,omitempty"`
	LastMilestone string               `json:"last_milestone,omitempty"`
	LogTail       string               `json:"log_tail,omitempty"`
	Usage         *worker.UsageMetrics `json:"usage,omitempty"`
	PhaseElapsed  map[string]float64   `json:"phase_elapsed,omitempty"`
	StartedAt     string               `json:"started_at,omitempty"`
	UpdatedAt     string               `json:"updated_at"`
}

// LiveStatus represents the full status snapshot written to .agents/status.json
// or aggregated from .agents/runs/<run_id>/tasks/*.json.
type LiveStatus struct {
	RunID         string           `json:"run_id,omitempty"`
	PID           int              `json:"pid,omitempty"`
	Mode          string           `json:"mode,omitempty"`
	State         string           `json:"state,omitempty"`
	ActiveWorkers int              `json:"active_workers,omitempty"`
	ProcessAlive  bool             `json:"process_alive,omitempty"`
	FeatureBranch string           `json:"feature_branch"`
	StartedAt     string           `json:"started_at"`
	UpdatedAt     string           `json:"updated_at"`
	Paused        bool             `json:"paused,omitempty"`
	Bottleneck    string           `json:"bottleneck,omitempty"`
	Tasks         []TaskLiveStatus `json:"tasks"`
}

// AggregateRunStatus builds a LiveStatus snapshot by reading every task JSON file
// inside <runDir>/tasks.
func AggregateRunStatus(runDir, featureBranch string) (LiveStatus, error) {
	tasksDir := filepath.Join(runDir, "tasks")
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return LiveStatus{
				RunID:         filepath.Base(runDir),
				FeatureBranch: featureBranch,
				Tasks:         []TaskLiveStatus{},
			}, nil
		}
		return LiveStatus{}, fmt.Errorf("read run tasks dir %q: %w", tasksDir, err)
	}

	var tasks []TaskLiveStatus
	phaseTotals := make(map[string]float64)
	var earliestStart, latestUpdate string
	active := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(tasksDir, e.Name()))
		if readErr != nil {
			continue
		}
		var t TaskLiveStatus
		if json.Unmarshal(data, &t) != nil {
			continue
		}
		tasks = append(tasks, t)
		if t.Status == "IN_PROGRESS" {
			active++
		}
		if t.StartedAt != "" && (earliestStart == "" || t.StartedAt < earliestStart) {
			earliestStart = t.StartedAt
		}
		if t.UpdatedAt != "" && (latestUpdate == "" || t.UpdatedAt > latestUpdate) {
			latestUpdate = t.UpdatedAt
		}
		for ph, sec := range t.PhaseElapsed {
			phaseTotals[ph] += sec
		}
	}
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].Wave != tasks[j].Wave {
			return tasks[i].Wave < tasks[j].Wave
		}
		return tasks[i].ID < tasks[j].ID
	})

	state := "running"
	switch {
	case len(tasks) == 0:
		state = "unknown"
	case active > 0:
		state = "running"
	case AllStatusTasksTerminal(tasks):
		hasBlocked := false
		for _, t := range tasks {
			if t.Status == "BLOCKED" {
				hasBlocked = true
				break
			}
		}
		if hasBlocked {
			state = "blocked"
		} else {
			state = "completed"
		}
	default:
		hasIntegrateFailed := false
		allGatePassedOrDone := true
		for _, t := range tasks {
			if t.Status == "INTEGRATE_FAILED" {
				hasIntegrateFailed = true
			}
			if t.Status != "GATE_PASSED" && t.Status != "DONE" {
				allGatePassedOrDone = false
			}
		}
		switch {
		case hasIntegrateFailed:
			state = "integrate_failed"
		case allGatePassedOrDone:
			state = "gate_passed"
		}
	}

	return LiveStatus{
		RunID:         filepath.Base(runDir),
		Mode:          "single_task",
		State:         state,
		ActiveWorkers: active,
		FeatureBranch: featureBranch,
		StartedAt:     earliestStart,
		UpdatedAt:     latestUpdate,
		Bottleneck:    ComputePhaseBottleneck(phaseTotals),
		Tasks:         tasks,
	}, nil
}

// ComputePhaseBottleneck returns a concise "<phase> (<pct>%)" summary for the slowest phase.
func ComputePhaseBottleneck(phaseTotals map[string]float64) string {
	var total float64
	var topPhase string
	var topVal float64
	for ph, sec := range phaseTotals {
		if sec <= 0 {
			continue
		}
		total += sec
		if sec > topVal || (sec == topVal && ph < topPhase) {
			topVal = sec
			topPhase = ph
		}
	}
	if total <= 0 || topPhase == "" {
		return ""
	}
	return fmt.Sprintf("%s (%.0f%%)", topPhase, (topVal/total)*100)
}

// FormatLiveStatusTable renders the lightweight live TUI table with per-worker
// milestones/log tails, cache hit metrics, and control hints.
func FormatLiveStatusTable(live LiveStatus) string {
	var buf strings.Builder
	doneCount := 0
	blockedCount := 0
	var totalUsage worker.UsageMetrics
	for _, t := range live.Tasks {
		switch t.Status {
		case "DONE":
			doneCount++
		case "BLOCKED":
			blockedCount++
		}
		if t.Usage != nil {
			totalUsage.Add(*t.Usage)
		}
	}
	cacheHitRate := 0.0
	if denom := totalUsage.Input + totalUsage.CacheRead; denom > 0 {
		cacheHitRate = float64(totalUsage.CacheRead) / float64(denom) * 100
	}
	stateLabel := "RUNNING"
	if live.Paused {
		stateLabel = "PAUSED"
	} else if AllStatusTasksTerminal(live.Tasks) {
		stateLabel = "COMPLETE"
	}
	bottleneckPart := ""
	if live.Bottleneck != "" {
		bottleneckPart = " | Bottleneck: " + live.Bottleneck
	}
	fmt.Fprintf(&buf, "Branch: %s [%s] | Progress: %d/%d done (%d blocked) | CacheHit: %.1f%%%s | Updated: %s\n",
		live.FeatureBranch, stateLabel, doneCount, len(live.Tasks), blockedCount, cacheHitRate, bottleneckPart, live.UpdatedAt)
	tw := tabwriter.NewWriter(&buf, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tWAVE\tSTATUS\tPHASE\tATTEMPT\tTHINKING\tELAPSED\tMILESTONE / LOG TAIL")
	for _, t := range live.Tasks {
		milestone := t.LastMilestone
		if t.LogTail != "" && t.LogTail != milestone {
			if milestone == "" {
				milestone = t.LogTail
			} else {
				milestone = milestone + " | " + t.LogTail
			}
		}
		if milestone == "" {
			milestone = "-"
		}
		if len(milestone) > 72 {
			milestone = milestone[:69] + "..."
		}
		thinking := t.Thinking
		if thinking == "" {
			thinking = "-"
		}
		phase := t.Phase
		if phase == "" {
			phase = "-"
		}
		elapsed := formatLiveTaskElapsed(t)
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%d\t%s\t%s\t%s\n",
			t.ID, t.Wave, t.Status, phase, t.Attempt, thinking, elapsed, milestone)
	}
	_ = tw.Flush()
	fmt.Fprintln(&buf, "Controls: takt retry <id> | approve-scope <id> <file> | inspect <id> | Ctrl+C exit")
	return buf.String()
}

func formatLiveTaskElapsed(t TaskLiveStatus) string {
	if t.Status == "IN_PROGRESS" && t.StartedAt != "" {
		if start, err := time.Parse(time.RFC3339, t.StartedAt); err == nil {
			return time.Since(start).Round(time.Second).String()
		}
	}
	return formatTaskElapsed(t.StartedAt, t.UpdatedAt)
}

func formatTaskElapsed(startedAt, updatedAt string) string {
	if startedAt == "" || updatedAt == "" {
		return "-"
	}
	start, err1 := time.Parse(time.RFC3339, startedAt)
	end, err2 := time.Parse(time.RFC3339, updatedAt)
	if err1 != nil || err2 != nil || end.Before(start) {
		return "-"
	}
	return end.Sub(start).Round(time.Second).String()
}

// AllStatusTasksTerminal reports whether every task in tasks is DONE or BLOCKED.
func AllStatusTasksTerminal(tasks []TaskLiveStatus) bool {
	if len(tasks) == 0 {
		return false
	}
	for _, t := range tasks {
		if t.Status != "DONE" && t.Status != "BLOCKED" {
			return false
		}
	}
	return true
}

const logTailWindowBytes = 8 * 1024

// ReadLastLogLine reads the last non-empty line from path using a bounded tail seek.
func ReadLastLogLine(path string) string {
	lines := ReadLastLogLines(path, 1)
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

// ReadLastLogLines returns up to the last n non-empty lines from path in file order,
// reading only an O(1) tail window of at most 8KB.
func ReadLastLogLines(path string, n int) []string {
	if n <= 0 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.Size() <= 0 {
		return nil
	}
	offset := info.Size() - logTailWindowBytes
	if offset < 0 {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, logTailWindowBytes))
	if err != nil || len(data) == 0 {
		return nil
	}

	parts := strings.Split(string(data), "\n")
	if offset > 0 && len(parts) > 1 {
		parts = parts[1:]
	}
	lines := make([]string, 0, n)
	for i := len(parts) - 1; i >= 0 && len(lines) < n; i-- {
		line := strings.TrimSpace(parts[i])
		if line != "" {
			lines = append(lines, line)
		}
	}
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return lines
}

// WatchStatus polls statusPath and prints updated TUI snapshots until all tasks are terminal or ctx is cancelled.
func WatchStatus(ctx context.Context, statusPath string, interval time.Duration) error {
	if strings.TrimSpace(statusPath) == "" {
		return errors.New("-status path must not be empty when using -watch")
	}
	if interval <= 0 {
		interval = time.Second
	}
	var lastUpdated string
	waitingPrinted := false
	logsDir := filepath.Join(filepath.Dir(statusPath), "logs")

	renderOnce := func() (done bool, err error) {
		data, err := os.ReadFile(statusPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if !waitingPrinted {
					fmt.Printf("Waiting for status file %s...\n", statusPath)
					waitingPrinted = true
				}
				return false, nil
			}
			return false, fmt.Errorf("read status %q: %w", statusPath, err)
		}
		var live LiveStatus
		if err := json.Unmarshal(data, &live); err != nil {
			return false, nil
		}
		for i := range live.Tasks {
			if live.Tasks[i].LogTail == "" {
				logPath := filepath.Join(logsDir, live.Tasks[i].ID+".log")
				if tail := ReadLastLogLine(logPath); tail != "" {
					live.Tasks[i].LogTail = tail
				}
			}
		}
		if live.UpdatedAt != lastUpdated || lastUpdated == "" {
			lastUpdated = live.UpdatedAt
			if isStdoutTTY() {
				fmt.Print("\033[H\033[2J")
			}
			fmt.Print(FormatLiveStatusTable(live))
		}
		if AllStatusTasksTerminal(live.Tasks) {
			return true, nil
		}
		return false, nil
	}

	if done, err := renderOnce(); err != nil || done {
		return err
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if done, err := renderOnce(); err != nil || done {
				return err
			}
		}
	}
}

// LiveProgressRenderer renders a compact multi-line status block.
// In TTY mode it redraws in place with ANSI cursor-up/clear-line sequences
// and leaves no trailing residual lines; in plain/non-TTY mode it emits
// one plain line per update. All methods are concurrency-safe.
type LiveProgressRenderer struct {
	mu        sync.Mutex
	w         io.Writer
	plain     bool
	useANSI   bool
	prevLines int
	lines     map[string]string
	order     []string
	closed    bool
}

// NewLiveProgressRenderer creates a renderer writing to w.
// ANSI is enabled only when tty is true and plain is false.
func NewLiveProgressRenderer(w io.Writer, tty, plain bool) *LiveProgressRenderer {
	if w == nil {
		w = io.Discard
	}
	r := &LiveProgressRenderer{w: w, plain: plain, useANSI: tty && !plain, lines: make(map[string]string)}
	return r
}

// NewLiveProgressRendererForStdout creates a renderer bound to os.Stdout,
// auto-detecting TTY unless plain is true.
func NewLiveProgressRendererForStdout(plain bool) *LiveProgressRenderer {
	return NewLiveProgressRenderer(os.Stdout, isStdoutTTY(), plain)
}

// IsANSI reports whether ANSI in-place rendering is active.
func (r *LiveProgressRenderer) IsANSI() bool { return r != nil && r.useANSI }

// IsPlain reports whether plain line mode is active.
func (r *LiveProgressRenderer) IsPlain() bool { return r == nil || r.plain || !r.useANSI }

// SetTask sets/replaces the status line for id. Empty text removes the line.
func (r *LiveProgressRenderer) SetTask(id, text string) {
	if r == nil {
		return
	}
	text = strings.TrimSpace(text)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if text == "" {
		if _, ok := r.lines[id]; ok {
			delete(r.lines, id)
			for i, v := range r.order {
				if v == id {
					r.order = append(r.order[:i], r.order[i+1:]...)
					break
				}
			}
		}
	} else {
		if _, ok := r.lines[id]; !ok {
			r.order = append(r.order, id)
		}
		r.lines[id] = text
	}
	if !r.useANSI {
		if text != "" {
			_, _ = fmt.Fprintln(r.w, text)
		}
		return
	}
	r.renderLocked()
}

// Update is an alias for SetTask using single-line anonymous updates appended in order.
// Each call with a distinct key replaces that key's line; repeated calls with same key update in place.
func (r *LiveProgressRenderer) Update(key, text string) { r.SetTask(key, text) }

// Render emits a plain line immediately (non-TTY/plain) or updates the block (TTY).
func (r *LiveProgressRenderer) Render(line string) {
	line = strings.TrimSpace(line)
	if line == "" || r == nil {
		return
	}
	if !r.useANSI || r.plain {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.closed {
			return
		}
		_, _ = fmt.Fprintln(r.w, line)
		return
	}
	// In ANSI mode treat line as a keyed line keyed by its prefix before ':' or full line.
	key := line
	if idx := strings.Index(line, ":"); idx > 0 && idx < 32 {
		key = line[:idx]
	}
	r.SetTask(key, line)
}

// Flush forces a redraw of the current block (TTY) or is a no-op (plain).
func (r *LiveProgressRenderer) Flush() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.renderLocked()
}

// Close finalizes rendering. In ANSI mode it moves below the block and ensures
// no half-drawn residual lines remain. Idempotent and concurrency-safe.
func (r *LiveProgressRenderer) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	if r.useANSI && r.prevLines > 0 {
		_, _ = fmt.Fprint(r.w, "\r\n")
		r.prevLines = 0
	}
}

func (r *LiveProgressRenderer) renderLocked() {
	if r.closed {
		return
	}
	lines := make([]string, 0, len(r.order))
	for _, id := range r.order {
		if s, ok := r.lines[id]; ok && s != "" {
			lines = append(lines, s)
		}
	}
	if !r.useANSI {
		return
	}
	var buf strings.Builder
	if r.prevLines > 0 {
		buf.WriteString(fmt.Sprintf("\x1b[%dA", r.prevLines))
	}
	for i, ln := range lines {
		buf.WriteString("\r\x1b[2K" + ln)
		if i < len(lines)-1 {
			buf.WriteString("\r\n")
		}
	}
	// Clear leftover lines from previous larger block.
	if r.prevLines > len(lines) {
		for i := len(lines); i < r.prevLines; i++ {
			buf.WriteString("\r\n\r\x1b[2K")
		}
		buf.WriteString(fmt.Sprintf("\x1b[%dA", r.prevLines-len(lines)))
	}
	if len(lines) > 0 {
		// Stay at end of block without trailing newline so next render can cursor-up.
	}
	_, _ = io.WriteString(r.w, buf.String())
	r.prevLines = len(lines)
}

func isStdoutTTY() bool {
	info, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

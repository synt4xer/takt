package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/synt4xer/takt/internal/worker"
)

// TaskLiveStatus captures per-task status for .agents/status.json and -watch TUI.
type TaskLiveStatus struct {
	ID            string               `json:"id"`
	Wave          int                  `json:"wave"`
	Status        string               `json:"status"`
	Phase         string               `json:"phase,omitempty"`
	Attempt       int                  `json:"attempt"`
	MaxAttempts   int                  `json:"max_attempts"`
	Thinking      string               `json:"thinking,omitempty"`
	LastMilestone string               `json:"last_milestone,omitempty"`
	LogTail       string               `json:"log_tail,omitempty"`
	Usage         *worker.UsageMetrics `json:"usage,omitempty"`
	PhaseElapsed  map[string]float64   `json:"phase_elapsed,omitempty"`
	StartedAt     string               `json:"started_at,omitempty"`
	UpdatedAt     string               `json:"updated_at"`
}

// LiveStatus represents the full status snapshot written to .agents/status.json.
type LiveStatus struct {
	FeatureBranch string           `json:"feature_branch"`
	StartedAt     string           `json:"started_at"`
	UpdatedAt     string           `json:"updated_at"`
	Paused        bool             `json:"paused,omitempty"`
	Bottleneck    string           `json:"bottleneck,omitempty"`
	Tasks         []TaskLiveStatus `json:"tasks"`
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

func isStdoutTTY() bool {
	info, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

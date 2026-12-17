package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

const MaxArchivedRuns = 20

// TotalTokens returns input+output+cache_read+cache_write for u.
// Token-only accounting: no USD pricing is applied.
func TotalTokens(u worker.UsageMetrics) int64 {
	return u.Input + u.Output + u.CacheRead + u.CacheWrite
}

// TotalTokensForReport sums TotalTokens across report tasks (its TotalUsage).
func TotalTokensForReport(rep RunReport) int64 {
	return TotalTokens(rep.TotalUsage)
}

// ExceedsMaxTokens reports whether u's total tokens exceed limit.
// A non-positive limit means no budget is set and never exceeds.
func ExceedsMaxTokens(u worker.UsageMetrics, limit int64) bool {
	if limit <= 0 {
		return false
	}
	return TotalTokens(u) > limit
}

// ExceedsMaxTokensForReport reports whether the report total exceeds limit.
func ExceedsMaxTokensForReport(rep RunReport, limit int64) bool {
	return ExceedsMaxTokens(rep.TotalUsage, limit)
}

// PhaseDurations records per-phase execution timings (in seconds) for a task.
type PhaseDurations struct {
	QueueWait     float64 `json:"queue_wait,omitempty"`
	WorktreeSetup float64 `json:"worktree_setup,omitempty"`
	Worker        float64 `json:"worker,omitempty"`
	Gate          float64 `json:"gate,omitempty"`
	Integrate     float64 `json:"integrate,omitempty"`
}

// HasData reports whether any phase duration is non-zero.
func (p PhaseDurations) HasData() bool {
	return p.QueueWait > 0 || p.WorktreeSetup > 0 || p.Worker > 0 || p.Gate > 0 || p.Integrate > 0
}

// Add accumulates another PhaseDurations into p.
func (p *PhaseDurations) Add(other PhaseDurations) {
	p.QueueWait += other.QueueWait
	p.WorktreeSetup += other.WorktreeSetup
	p.Worker += other.Worker
	p.Gate += other.Gate
	p.Integrate += other.Integrate
}

// Ptr returns a heap copy when any phase is non-zero, or nil otherwise.
func (p PhaseDurations) Ptr() *PhaseDurations {
	if !p.HasData() {
		return nil
	}
	cp := p
	return &cp
}

// Bottleneck returns the phase name with the highest duration, its duration, and its share [0..1].
func (p PhaseDurations) Bottleneck() (string, float64, float64) {
	total := p.QueueWait + p.WorktreeSetup + p.Worker + p.Gate + p.Integrate
	if total <= 0 {
		return "", 0, 0
	}
	phases := []struct {
		name string
		val  float64
	}{
		{"queue_wait", p.QueueWait},
		{"worktree_setup", p.WorktreeSetup},
		{"worker", p.Worker},
		{"gate", p.Gate},
		{"integrate", p.Integrate},
	}
	bestName := phases[0].name
	bestVal := phases[0].val
	for _, ph := range phases[1:] {
		if ph.val > bestVal {
			bestName = ph.name
			bestVal = ph.val
		}
	}
	return bestName, bestVal, bestVal / total
}

// TaskExecStats captures per-task execution duration, token usage, and integrated commit hash.
type TaskExecStats struct {
	Duration   time.Duration
	Usage      worker.UsageMetrics
	CommitHash string
	Phases     PhaseDurations
}

// TaskReport is the per-task entry in RunReport.
type TaskReport struct {
	ID          string              `json:"id"`
	Wave        int                 `json:"wave"`
	Status      string              `json:"status"`
	Attempts    int                 `json:"attempts"`
	DurationSec float64             `json:"duration_sec"`
	Phases      *PhaseDurations     `json:"phases,omitempty"`
	CommitHash  string              `json:"commit_hash,omitempty"`
	Usage       worker.UsageMetrics `json:"usage,omitempty"`
	LastError   string              `json:"last_error,omitempty"`
}

// RunReport is the structured JSON report written to .agents/last-run.json.
type RunReport struct {
	FeatureBranch string              `json:"feature_branch"`
	BaseCommit    string              `json:"base_commit,omitempty"`
	StartedAt     string              `json:"started_at"`
	FinishedAt    string              `json:"finished_at"`
	DurationSec   float64             `json:"duration_sec"`
	Success       bool                `json:"success"`
	Error         string              `json:"error,omitempty"`
	Tasks         []TaskReport        `json:"tasks"`
	TotalUsage    worker.UsageMetrics `json:"total_usage"`
}

type runLedgerEntry struct {
	RunID       string              `json:"run_id"`
	TaskID      string              `json:"task_id"`
	Wave        int                 `json:"wave"`
	Status      string              `json:"status"`
	Attempts    int                 `json:"attempts"`
	DurationSec float64             `json:"duration_sec"`
	Phases      *PhaseDurations     `json:"phases,omitempty"`
	CommitHash  string              `json:"commit_hash,omitempty"`
	Usage       worker.UsageMetrics `json:"usage"`
	Timestamp   string              `json:"timestamp"`
}

// FormatExecutionSummary renders the final execution summary table.
func FormatExecutionSummary(tasks []plan.Task, stats map[string]TaskExecStats) string {
	var buf strings.Builder
	buf.WriteString("\n==> Execution Summary\n")
	tw := tabwriter.NewWriter(&buf, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tSTATUS\tATTEMPTS\tDURATION\tCACHE%")

	var totalAttempts int
	var totalDuration time.Duration
	var totalUsage worker.UsageMetrics
	doneCount := 0

	for _, t := range tasks {
		if t.Status == plan.StatusDone {
			doneCount++
		}
		totalAttempts += t.Attempts

		st := stats[t.ID]
		totalDuration += st.Duration
		totalUsage.Add(st.Usage)

		durStr := "-"
		if st.Duration > 0 {
			durStr = st.Duration.Round(100 * time.Millisecond).String()
		}
		cacheStr := "-"
		if st.Usage.HasData() {
			cacheStr = fmt.Sprintf("%.0f%%", st.Usage.CacheHitPct())
		}

		_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n",
			t.ID, t.Status, t.Attempts, durStr, cacheStr)
	}

	totalDurStr := "-"
	if totalDuration > 0 {
		totalDurStr = totalDuration.Round(100 * time.Millisecond).String()
	}
	totalCacheStr := "-"
	if totalUsage.HasData() {
		totalCacheStr = fmt.Sprintf("%.0f%%", totalUsage.CacheHitPct())
	}
	_, _ = fmt.Fprintf(tw, "TOTAL\t%d/%d DONE\t%d\t%s\t%s\n",
		doneCount, len(tasks), totalAttempts, totalDurStr, totalCacheStr)

	_ = tw.Flush()
	return buf.String()
}

// WriteRunReport atomically writes a RunReport JSON file to reportPath.
func WriteRunReport(reportPath string, p *plan.Plan, stats map[string]TaskExecStats, startedAt time.Time, runErr error) error {
	finishedAt := time.Now().UTC()
	rep := RunReport{
		FeatureBranch: p.FeatureBranch,
		BaseCommit:    p.BaseCommit,
		StartedAt:     startedAt.Format(time.RFC3339),
		FinishedAt:    finishedAt.Format(time.RFC3339),
		DurationSec:   finishedAt.Sub(startedAt).Seconds(),
		Success:       runErr == nil,
		Tasks:         make([]TaskReport, 0, len(p.Tasks)),
	}
	if runErr != nil {
		rep.Error = runErr.Error()
	}

	for _, t := range p.Tasks {
		st, executed := stats[t.ID]
		commitHash := t.CommitHash
		if commitHash == "" {
			commitHash = st.CommitHash
		}
		var usage worker.UsageMetrics
		if t.Usage != nil {
			usage = *t.Usage
		} else if executed {
			usage = st.Usage
		}
		durSec := t.DurationSec
		if durSec == 0 && executed {
			durSec = st.Duration.Seconds()
		}
		rep.TotalUsage.Add(usage)
		rep.Tasks = append(rep.Tasks, TaskReport{
			ID:          t.ID,
			Wave:        t.Wave,
			Status:      t.Status,
			Attempts:    t.Attempts,
			DurationSec: durSec,
			Phases:      st.Phases.Ptr(),
			CommitHash:  commitHash,
			Usage:       usage,
			LastError:   t.LastError,
		})
	}

	if err := os.MkdirAll(filepath.Dir(reportPath), 0o755); err != nil {
		return fmt.Errorf("mkdir report dir: %w", err)
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report: %w", err)
	}
	data = append(data, '\n')
	tmp := reportPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write report tmp: %w", err)
	}
	if err := os.Rename(tmp, reportPath); err != nil {
		return fmt.Errorf("rename report tmp: %w", err)
	}
	return nil
}

// RecordTaskTelemetry accumulates duration and usage onto p.Tasks[idx].
func RecordTaskTelemetry(p *plan.Plan, idx int, dur time.Duration, usage worker.UsageMetrics) {
	if p == nil || idx < 0 || idx >= len(p.Tasks) {
		return
	}
	p.Tasks[idx].DurationSec += dur.Seconds()
	if usage.HasData() {
		if p.Tasks[idx].Usage == nil {
			u := usage
			p.Tasks[idx].Usage = &u
		} else {
			p.Tasks[idx].Usage.Add(usage)
		}
	}
}

// AppendRunLedger appends a per-task telemetry entry to .agents/runs/<runID>/ledger.jsonl.
func AppendRunLedger(repoRoot, runID string, t plan.Task, dur time.Duration, usage worker.UsageMetrics) error {
	return AppendRunLedgerWithPhases(repoRoot, runID, t, dur, PhaseDurations{}, usage)
}

// AppendRunLedgerWithPhases appends a per-task telemetry entry with phase timings to .agents/runs/<runID>/ledger.jsonl.
func AppendRunLedgerWithPhases(repoRoot, runID string, t plan.Task, dur time.Duration, phases PhaseDurations, usage worker.UsageMetrics) error {
	if strings.TrimSpace(repoRoot) == "" || strings.TrimSpace(runID) == "" {
		return nil
	}
	runDir := filepath.Join(repoRoot, ".agents", "runs", runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return err
	}
	entry := runLedgerEntry{
		RunID:       runID,
		TaskID:      t.ID,
		Wave:        t.Wave,
		Status:      t.Status,
		Attempts:    t.Attempts,
		DurationSec: dur.Seconds(),
		Phases:      phases.Ptr(),
		CommitHash:  t.CommitHash,
		Usage:       usage,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(runDir, "ledger.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// ArchiveTaskLogs copies .agents/logs/<taskID>.log(.1) into .agents/runs/<runID>/logs/.
func ArchiveTaskLogs(repoRoot, runID, taskID string) {
	if strings.TrimSpace(repoRoot) == "" || strings.TrimSpace(taskID) == "" {
		return
	}
	if strings.TrimSpace(runID) == "" {
		runID = time.Now().UTC().Format("20060102T150405Z")
	}
	srcDir := filepath.Join(repoRoot, ".agents", "logs")
	dstDir := filepath.Join(repoRoot, ".agents", "runs", runID, "logs")
	for _, suffix := range []string{".log", ".log.1"} {
		src := filepath.Join(srcDir, taskID+suffix)
		info, err := os.Stat(src)
		if err != nil || info.IsDir() {
			continue
		}
		if mkErr := os.MkdirAll(dstDir, 0o755); mkErr != nil {
			continue
		}
		dst := filepath.Join(dstDir, taskID+suffix)
		_ = vcs.CopyPathRecursive(src, dst, info)
	}
}

// PruneOldRuns retains only the most recent keep run directories under .agents/runs.
func PruneOldRuns(repoRoot string, keep int) {
	if keep <= 0 {
		return
	}
	runsDir := filepath.Join(repoRoot, ".agents", "runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		return
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	if len(dirs) <= keep {
		return
	}
	sort.Strings(dirs)
	for _, old := range dirs[:len(dirs)-keep] {
		_ = os.RemoveAll(filepath.Join(runsDir, old))
	}
}

// CleanTaskLogs removes active log files for taskID under .agents/logs.
func CleanTaskLogs(repoRoot, taskID string) {
	if taskID == "" {
		return
	}
	logsDir := filepath.Join(repoRoot, ".agents", "logs")
	_ = os.Remove(filepath.Join(logsDir, taskID+".log"))
	_ = os.Remove(filepath.Join(logsDir, taskID+".log.1"))
}

// RotateTaskLogIfNeeded rotates logPath to logPath.1 when size >= maxBytes.
func RotateTaskLogIfNeeded(logPath string, maxBytes int64) error {
	if maxBytes <= 0 {
		return nil
	}
	info, err := os.Stat(logPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Size() < maxBytes {
		return nil
	}
	return os.Rename(logPath, logPath+".1")
}

// AppendReviewEntry appends a task completion line to reviewPath.
func AppendReviewEntry(reviewPath string, t plan.Task, commitMsg, hash string, files []string, usage worker.UsageMetrics) error {
	if err := os.MkdirAll(filepath.Dir(reviewPath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(reviewPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	meta := fmt.Sprintf("`%s`, wave %d, attempts %d", hash, t.Wave, t.Attempts)
	if s := usage.Summary(); s != "" {
		meta += ", " + s
	}
	entry := fmt.Sprintf("- **%s** (%s): %s — files: %s\n",
		t.ID, meta, commitMsg, strings.Join(files, ", "))
	_, err = f.WriteString(entry)
	return err
}

// RecordTaskHistory appends a HistoryRecord to .agents/history.jsonl.
func RecordTaskHistory(repoRoot, runID string, t plan.Task, dur time.Duration, usage worker.UsageMetrics, errMsg string) {
	RecordTaskHistoryWithPhases(repoRoot, runID, t, dur, PhaseDurations{}, usage, errMsg)
}

// RecordTaskHistoryWithPhases appends a HistoryRecord with phase timings to .agents/history.jsonl.
func RecordTaskHistoryWithPhases(repoRoot, runID string, t plan.Task, dur time.Duration, phases PhaseDurations, usage worker.UsageMetrics, errMsg string) {
	recordTaskHistory(repoRoot, runID, nil, "", t, dur, phases, usage, errMsg)
}

// RecordTaskHistoryWithPlanAndPhases appends a HistoryRecord using the effective
// resolved runner, model, and thinking level for the task.
func RecordTaskHistoryWithPlanAndPhases(repoRoot, runID string, p *plan.Plan, defaultRunner string, t plan.Task, dur time.Duration, phases PhaseDurations, usage worker.UsageMetrics, errMsg string) {
	recordTaskHistory(repoRoot, runID, p, defaultRunner, t, dur, phases, usage, errMsg)
}

func recordTaskHistory(repoRoot, runID string, p *plan.Plan, defaultRunner string, t plan.Task, dur time.Duration, phases PhaseDurations, usage worker.UsageMetrics, errMsg string) {
	if strings.TrimSpace(repoRoot) == "" {
		return
	}
	attempt := t.Attempts
	if attempt < 1 {
		attempt = 1
	}
	runner, model := plan.ResolveRunnerAndModelForAttempt(p, t, defaultRunner, attempt, false)
	thinking := plan.ResolveThinking(t.Thinking, attempt)
	rec := HistoryRecord{
		Timestamp:       time.Now().UTC().Format(time.RFC3339),
		RunID:           runID,
		TaskID:          t.ID,
		Packages:        ExtractPackages(t.WritableFiles),
		Status:          t.Status,
		Attempts:        t.Attempts,
		DurationSec:     dur.Seconds(),
		Phases:          phases.Ptr(),
		FailureCategory: ClassifyFailure(errMsg),
		Runner:          runner,
		Model:           model,
		Thinking:        thinking,
		CacheHitRate:    usage.CacheHitPct(),
	}
	_ = AppendHistory(filepath.Join(repoRoot, ".agents", "history.jsonl"), rec)
}

package telemetry

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/worker"
)

func TestFormatExecutionSummary(t *testing.T) {
	tasks := []plan.Task{
		{ID: "T1", Status: plan.StatusDone, Attempts: 1},
		{ID: "T2", Status: plan.StatusBlocked, Attempts: 3},
	}
	stats := map[string]TaskExecStats{
		"T1": {
			Duration: 12400 * time.Millisecond,
			Usage:    worker.UsageMetrics{Input: 22, CacheRead: 78},
		},
		"T2": {
			Duration: 45100 * time.Millisecond,
			Usage:    worker.UsageMetrics{Input: 58, CacheRead: 42},
		},
	}
	out := FormatExecutionSummary(tasks, stats)
	for _, want := range []string{
		"==> Execution Summary",
		"ID", "STATUS", "ATTEMPTS", "DURATION", "CACHE%",
		"T1", "DONE", "12.4s", "78%",
		"T2", "BLOCKED", "45.1s", "42%",
		"TOTAL", "1/2 DONE", "57.5s", "60%",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected summary to contain %q, got:\n%s", want, out)
		}
	}
}

func TestWriteRunReport(t *testing.T) {
	tmp := t.TempDir()
	reportPath := filepath.Join(tmp, ".agents", "last-run.json")
	started := time.Now().UTC().Add(-2 * time.Second)
	p := &plan.Plan{
		FeatureBranch: "feat/report-test",
		BaseCommit:    "abc1234",
		Tasks: []plan.Task{
			{ID: "T1", Wave: 1, Status: plan.StatusDone, Attempts: 1, CommitHash: "deadbeef"},
			{ID: "T2", Wave: 2, Status: plan.StatusBlocked, Attempts: 3, LastError: "boom"},
		},
	}
	stats := map[string]TaskExecStats{
		"T1": {Duration: 1200 * time.Millisecond, Usage: worker.UsageMetrics{Input: 100, CacheRead: 50, Output: 20}, CommitHash: "deadbeef"},
		"T2": {Duration: 800 * time.Millisecond, Usage: worker.UsageMetrics{Input: 200, CacheRead: 0, Output: 10}},
	}
	if err := WriteRunReport(reportPath, p, stats, started, errors.New("wave 2 failed")); err != nil {
		t.Fatalf("WriteRunReport failed: %v", err)
	}

	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var rep RunReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if rep.Success {
		t.Fatalf("expected Success=false")
	}
	if rep.FeatureBranch != "feat/report-test" || len(rep.Tasks) != 2 {
		t.Fatalf("unexpected report header/tasks: %+v", rep)
	}
	if rep.Tasks[0].CommitHash != "deadbeef" {
		t.Fatalf("expected T1 commit_hash deadbeef, got %q", rep.Tasks[0].CommitHash)
	}
	if rep.TotalUsage.Input != 300 || rep.TotalUsage.Output != 30 {
		t.Fatalf("unexpected total usage: %+v", rep.TotalUsage)
	}
}

func TestLogRotationAndCleanup(t *testing.T) {
	tmp := t.TempDir()
	logsDir := filepath.Join(tmp, ".agents", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	t1Log := filepath.Join(logsDir, "T1.log")
	if err := os.WriteFile(t1Log, []byte(strings.Repeat("x", 128)), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := RotateTaskLogIfNeeded(t1Log, 256); err != nil {
		t.Fatalf("rotate below threshold failed: %v", err)
	}
	if _, err := os.Stat(t1Log + ".1"); !os.IsNotExist(err) {
		t.Fatalf("did not expect rotation below threshold")
	}

	if err := RotateTaskLogIfNeeded(t1Log, 64); err != nil {
		t.Fatalf("rotate above threshold failed: %v", err)
	}
	if _, err := os.Stat(t1Log + ".1"); err != nil {
		t.Fatalf("expected rotated log %s.1, got err: %v", t1Log, err)
	}

	if err := os.WriteFile(t1Log, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	CleanTaskLogs(tmp, "T1")
	if _, err := os.Stat(t1Log); !os.IsNotExist(err) {
		t.Fatalf("expected T1.log to be removed")
	}
	if _, err := os.Stat(t1Log + ".1"); !os.IsNotExist(err) {
		t.Fatalf("expected T1.log.1 to be removed")
	}
}

func TestPersistentTelemetryLedgerAndArchive(t *testing.T) {
	repo := t.TempDir()
	runID := "20261216T010203Z"

	logsDir := filepath.Join(repo, ".agents", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logsDir, "T1.log")
	if err := os.WriteFile(logPath, []byte("event1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ArchiveTaskLogs(repo, runID, "T1")
	CleanTaskLogs(repo, "T1")

	archivedPath := filepath.Join(repo, ".agents", "runs", runID, "logs", "T1.log")
	if _, err := os.Stat(archivedPath); err != nil {
		t.Fatalf("expected archived log at %s: %v", archivedPath, err)
	}
	if _, err := os.Stat(logPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected active log %s removed after archive, err=%v", logPath, err)
	}

	p := &plan.Plan{
		FeatureBranch: "feat/telemetry",
		Tasks: []plan.Task{
			{ID: "T1", Wave: 1, Status: plan.StatusDone, Attempts: 1, CommitHash: "abc1234"},
			{ID: "T2", Wave: 2, Status: plan.StatusTodo, Attempts: 0},
		},
	}
	u1 := worker.UsageMetrics{Input: 100, Output: 25, CacheRead: 50}
	RecordTaskTelemetry(p, 0, 2*time.Second, u1)
	if err := AppendRunLedger(repo, runID, p.Tasks[0], 2*time.Second, u1); err != nil {
		t.Fatalf("AppendRunLedger failed: %v", err)
	}

	ledgerRaw, err := os.ReadFile(filepath.Join(repo, ".agents", "runs", runID, "ledger.jsonl"))
	if err != nil || !strings.Contains(string(ledgerRaw), `"task_id":"T1"`) {
		t.Fatalf("unexpected ledger.jsonl: %q, err=%v", string(ledgerRaw), err)
	}

	reportPath := filepath.Join(repo, ".agents", "last-run.json")
	stats := map[string]TaskExecStats{
		"T2": {Duration: 1 * time.Second, Usage: worker.UsageMetrics{Input: 10}},
	}
	if err := WriteRunReport(reportPath, p, stats, time.Now().UTC(), nil); err != nil {
		t.Fatalf("WriteRunReport failed: %v", err)
	}
	repBytes, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var rep RunReport
	if err := json.Unmarshal(repBytes, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Tasks[0].Usage.Input != 100 || rep.Tasks[0].DurationSec < 1.9 {
		t.Fatalf("expected T1 persisted telemetry preserved in last-run.json, got %+v", rep.Tasks[0])
	}
}

func TestHistoricalTelemetryRecommendations(t *testing.T) {
	dir := t.TempDir()
	histPath := filepath.Join(dir, ".agents", "history.jsonl")
	if got := ClassifyFailure("pi timed out after 6m0s"); got != "timeout" {
		t.Fatalf("expected timeout classification, got %q", got)
	}
	if got := ClassifyFailure("NEED_FILE: foo.go"); got != "scope" {
		t.Fatalf("expected scope classification, got %q", got)
	}

	recs := []HistoryRecord{
		{TaskID: "t-auth", Packages: []string{"internal/auth"}, Status: "BLOCKED", DurationSec: 220, FailureCategory: "timeout", Model: "m1", Thinking: "low"},
		{TaskID: "t-auth", Packages: []string{"internal/auth"}, Status: "DONE", DurationSec: 90, FailureCategory: "none", Model: "m2", Thinking: "high"},
	}
	for _, r := range recs {
		if err := AppendHistory(histPath, r); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := LoadHistory(histPath)
	if err != nil || len(loaded) != 2 {
		t.Fatalf("expected 2 history records, got %d err=%v", len(loaded), err)
	}
	advice := RecommendForTasks(loaded, []string{"t-auth"}, map[string][]string{"t-auth": {"internal/auth"}})
	if len(advice) != 1 || advice[0].RecommendedTimeout == "" || advice[0].RecommendedThink != "high" {
		t.Fatalf("unexpected adaptive recommendations: %+v", advice)
	}
}

func TestAppendRunLedgerDoesNotPruneOldRuns(t *testing.T) {
	repo := t.TempDir()
	runsDir := filepath.Join(repo, ".agents", "runs")
	for i := 0; i < MaxArchivedRuns+3; i++ {
		dir := filepath.Join(runsDir, time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC).Format("20060102T150405Z"))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	task := plan.Task{ID: "T1", Wave: 1, Status: plan.StatusDone, Attempts: 1}
	if err := AppendRunLedger(repo, "20260101T010000Z", task, time.Second, worker.UsageMetrics{}); err != nil {
		t.Fatalf("AppendRunLedger failed: %v", err)
	}

	entries, err := os.ReadDir(runsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != MaxArchivedRuns+4 {
		t.Fatalf("expected AppendRunLedger not to prune runs, got %d entries", len(entries))
	}

	PruneOldRuns(repo, MaxArchivedRuns)
	entries, err = os.ReadDir(runsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != MaxArchivedRuns {
		t.Fatalf("expected PruneOldRuns to keep %d runs, got %d", MaxArchivedRuns, len(entries))
	}
}

func TestPhaseDurationsReportLedgerAndHistoryBottleneck(t *testing.T) {
	repo := t.TempDir()
	phases := PhaseDurations{
		QueueWait:     0.5,
		WorktreeSetup: 6.0,
		Worker:        2.5,
		Gate:          0.8,
		Integrate:     0.2,
	}
	task := plan.Task{
		ID:            "T-PHASE",
		Wave:          1,
		Status:        plan.StatusDone,
		Attempts:      1,
		WritableFiles: []string{"internal/worker/worker.go"},
	}
	p := &plan.Plan{
		FeatureBranch: "feat/phases",
		Tasks:         []plan.Task{task},
	}
	stats := map[string]TaskExecStats{
		"T-PHASE": {
			Duration: 10 * time.Second,
			Phases:   phases,
		},
	}

	reportPath := filepath.Join(repo, ".agents", "last-run.json")
	if err := WriteRunReport(reportPath, p, stats, time.Now().Add(-10*time.Second), nil); err != nil {
		t.Fatalf("WriteRunReport: %v", err)
	}
	repData, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"phases"`, `"queue_wait": 0.5`, `"worktree_setup": 6`, `"worker": 2.5`, `"gate": 0.8`, `"integrate": 0.2`} {
		if !strings.Contains(string(repData), want) {
			t.Fatalf("expected report JSON to contain %s, got:\n%s", want, string(repData))
		}
	}

	runID := "20260101T020000Z"
	if err := AppendRunLedgerWithPhases(repo, runID, task, 10*time.Second, phases, worker.UsageMetrics{}); err != nil {
		t.Fatalf("AppendRunLedgerWithPhases: %v", err)
	}
	ledgerData, err := os.ReadFile(filepath.Join(repo, ".agents", "runs", runID, "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ledgerData), `"worktree_setup":6`) {
		t.Fatalf("expected ledger to record phase durations, got:\n%s", string(ledgerData))
	}

	RecordTaskHistoryWithPhases(repo, runID, task, 10*time.Second, phases, worker.UsageMetrics{}, "")
	hist, err := LoadHistory(filepath.Join(repo, ".agents", "history.jsonl"))
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(hist) != 1 || hist[0].Phases == nil || hist[0].Phases.WorktreeSetup != 6.0 {
		t.Fatalf("expected history record with phases, got: %+v", hist)
	}

	recs := RecommendForTasks(hist, []string{"T-PHASE"}, map[string][]string{"T-PHASE": {"internal/worker"}})
	if len(recs) != 1 || !strings.Contains(recs[0].Bottleneck, "worktree_setup (60%") {
		t.Fatalf("expected worktree_setup bottleneck recommendation, got: %+v", recs)
	}
}

func TestAppendReviewEntryAndRecordTaskHistory(t *testing.T) {
	dir := t.TempDir()
	reviewPath := filepath.Join(dir, ".agents", "REVIEW.md")
	task := plan.Task{ID: "T-1", Wave: 1, Attempts: 2, Model: "test-model", Thinking: "medium", Status: plan.StatusDone, WritableFiles: []string{"internal/gate/gate.go"}}
	usage := worker.UsageMetrics{Input: 100, Output: 50}

	if err := AppendReviewEntry(reviewPath, task, "feat: add gate", "deadbeef", []string{"internal/gate/gate.go"}, usage); err != nil {
		t.Fatalf("AppendReviewEntry: %v", err)
	}
	raw, err := os.ReadFile(reviewPath)
	if err != nil {
		t.Fatalf("ReadFile REVIEW.md: %v", err)
	}
	body := string(raw)
	if !strings.Contains(body, "**T-1**") || !strings.Contains(body, "`deadbeef`") || !strings.Contains(body, "internal/gate/gate.go") {
		t.Fatalf("unexpected REVIEW.md content: %s", body)
	}

	RecordTaskHistory("", "run-1", task, time.Second, usage, "")
	RecordTaskHistory(dir, "run-1", task, 2*time.Second, usage, "")
	hist, err := LoadHistory(filepath.Join(dir, ".agents", "history.jsonl"))
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(hist) != 1 || hist[0].TaskID != "T-1" || hist[0].RunID != "run-1" {
		t.Fatalf("unexpected history records: %+v", hist)
	}
}

func TestHistoryRecordPersistsEffectiveRunnerModelAndThinking(t *testing.T) {
	repo := t.TempDir()
	p := &plan.Plan{
		Model:           "plan-effective-model",
		Runner:          "plan-runner",
		EscalationModel: "strong-model",
	}
	task := plan.Task{
		ID:            "T-EFFECTIVE",
		Status:        plan.StatusDone,
		Attempts:      1,
		WritableFiles: []string{"internal/gate/gate.go"},
	}
	RecordTaskHistoryWithPlanAndPhases(repo, "run-effective", p, "default-runner", task, 3*time.Second, PhaseDurations{}, worker.UsageMetrics{}, "")

	hist, err := LoadHistory(filepath.Join(repo, ".agents", "history.jsonl"))
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(hist) != 1 {
		t.Fatalf("expected 1 history record, got %d", len(hist))
	}
	rec := hist[0]
	if rec.Runner != "plan-runner" || rec.Model != "plan-effective-model" || rec.Thinking != "low" {
		t.Fatalf("unexpected effective history fields: runner=%q model=%q thinking=%q", rec.Runner, rec.Model, rec.Thinking)
	}
}

func TestBuildPackageDurationMapP75(t *testing.T) {
	records := []HistoryRecord{
		{TaskID: "T1", Packages: []string{"internal/a"}, DurationSec: 10},
		{TaskID: "T2", Packages: []string{"internal/a"}, DurationSec: 20},
		{TaskID: "T3", Packages: []string{"internal/a"}, DurationSec: 30},
		{TaskID: "T4", Packages: []string{"internal/a"}, DurationSec: 40},
		{TaskID: "T5", Packages: []string{"internal/b"}, DurationSec: 5},
	}
	durations := BuildPackageDurationMap(records)
	if durations["internal/a"] != 30 {
		t.Fatalf("expected p75 for internal/a to be 30, got %v", durations["internal/a"])
	}
	if durations["internal/b"] != 5 {
		t.Fatalf("expected p75 for internal/b to be 5, got %v", durations["internal/b"])
	}

	repo := t.TempDir()
	histPath := filepath.Join(repo, ".agents", "history.jsonl")
	for _, rec := range records {
		if err := AppendHistory(histPath, rec); err != nil {
			t.Fatalf("AppendHistory: %v", err)
		}
	}
	loaded := HistoricalPackageP75(histPath)
	if loaded["internal/a"] != 30 {
		t.Fatalf("expected loaded p75 for internal/a to be 30, got %v", loaded["internal/a"])
	}
	if missing := HistoricalPackageP75(filepath.Join(repo, ".agents", "missing.jsonl")); len(missing) != 0 {
		t.Fatalf("expected empty map for missing history file, got %v", missing)
	}
}

func TestTotalTokensAndExceedsMaxTokens(t *testing.T) {
	u := worker.UsageMetrics{Input: 100, Output: 50, CacheRead: 30, CacheWrite: 20}
	if got := TotalTokens(u); got != 200 {
		t.Fatalf("TotalTokens=%d want 200", got)
	}
	if ExceedsMaxTokens(u, 200) {
		t.Fatalf("equal to limit should not exceed")
	}
	if !ExceedsMaxTokens(u, 199) {
		t.Fatalf("200 > 199 should exceed")
	}
	if ExceedsMaxTokens(u, 0) || ExceedsMaxTokens(u, -5) {
		t.Fatalf("non-positive limit means no budget")
	}
	zero := worker.UsageMetrics{}
	if TotalTokens(zero) != 0 || ExceedsMaxTokens(zero, 1) {
		t.Fatalf("zero usage should be 0 and not exceed positive limit")
	}
	rep := RunReport{TotalUsage: u}
	if TotalTokensForReport(rep) != 200 || ExceedsMaxTokensForReport(rep, 100) != true || ExceedsMaxTokensForReport(rep, 0) != false {
		t.Fatalf("report helpers mismatch: total=%d", TotalTokensForReport(rep))
	}
}

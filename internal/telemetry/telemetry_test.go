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
			Usage:    worker.UsageMetrics{Input: 22, CacheRead: 78, Cost: 0.0123},
		},
		"T2": {
			Duration: 45100 * time.Millisecond,
			Usage:    worker.UsageMetrics{Input: 58, CacheRead: 42, Cost: 0.0456},
		},
	}
	out := FormatExecutionSummary(tasks, stats)
	for _, want := range []string{
		"==> Execution Summary",
		"ID", "STATUS", "ATTEMPTS", "DURATION", "CACHE%", "COST",
		"T1", "DONE", "12.4s", "78%", "$0.0123",
		"T2", "BLOCKED", "45.1s", "42%", "$0.0456",
		"TOTAL", "1/2 DONE", "57.5s", "60%", "$0.0579",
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
		"T1": {Duration: 1200 * time.Millisecond, Usage: worker.UsageMetrics{Input: 100, CacheRead: 50, Output: 20, Cost: 0.01}, CommitHash: "deadbeef"},
		"T2": {Duration: 800 * time.Millisecond, Usage: worker.UsageMetrics{Input: 200, CacheRead: 0, Output: 10, Cost: 0.02}},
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

func TestMaxCostGuardrail(t *testing.T) {
	if err := CheckCostGuardrail(10.0, 0); err != nil {
		t.Fatalf("expected nil error when maxCost is 0, got %v", err)
	}
	if err := CheckCostGuardrail(1.25, 2.00); err != nil {
		t.Fatalf("expected nil error under budget, got %v", err)
	}
	err := CheckCostGuardrail(2.05, 2.00)
	if err == nil || !strings.Contains(err.Error(), "cost guardrail exceeded") {
		t.Fatalf("expected cost guardrail error, got %v", err)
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

func TestPersistentTelemetryLedgerArchiveAndCumulativeCost(t *testing.T) {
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
	u1 := worker.UsageMetrics{Input: 100, Output: 25, CacheRead: 50, Cost: 0.40}
	RecordTaskTelemetry(p, 0, 2*time.Second, u1)
	if err := AppendRunLedger(repo, runID, p.Tasks[0], 2*time.Second, u1); err != nil {
		t.Fatalf("AppendRunLedger failed: %v", err)
	}

	ledgerRaw, err := os.ReadFile(filepath.Join(repo, ".agents", "runs", runID, "ledger.jsonl"))
	if err != nil || !strings.Contains(string(ledgerRaw), `"task_id":"T1"`) {
		t.Fatalf("unexpected ledger.jsonl: %q, err=%v", string(ledgerRaw), err)
	}

	prior := PlanPriorCost(p.Tasks)
	if prior < 0.399 || prior > 0.401 {
		t.Fatalf("priorCost = %f, want 0.40", prior)
	}
	if err := CheckCostGuardrail(prior+0.15, 0.50); err == nil {
		t.Fatalf("expected cumulative cost guardrail error across resume")
	}

	reportPath := filepath.Join(repo, ".agents", "last-run.json")
	stats := map[string]TaskExecStats{
		"T2": {Duration: 1 * time.Second, Usage: worker.UsageMetrics{Input: 10, Cost: 0.05}},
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
	if rep.Tasks[0].Usage.Cost != 0.40 || rep.Tasks[0].DurationSec < 1.9 {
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

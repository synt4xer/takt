package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/scheduler"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/vcs"
)

func TestRunIntegrateRejectsPathTraversalAndPreservesStatus(t *testing.T) {
	repo := t.TempDir()
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	planPath := filepath.Join(repo, ".agents", "PLAN.json")
	p := &plan.Plan{
		FeatureBranch: "feat/int",
		Tasks: []plan.Task{
			{ID: "T1", Wave: 1, Status: plan.StatusInProgress, Title: "running", WritableFiles: []string{"a.go"}},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := runIntegrate(context.Background(), &buf, planPath, filepath.Join(repo, ".agents", "REVIEW.md"), "../../evil", "", "run-bad", "text", ""); err == nil {
		t.Fatal("expected error for path traversal task ID")
	}
	if _, err := os.Stat(filepath.Join(repo, ".agents", "runs", "run-bad", "evil.json")); !os.IsNotExist(err) {
		t.Fatalf("unexpected file written outside tasks/: err=%v", err)
	}

	if err := runIntegrate(context.Background(), &buf, planPath, filepath.Join(repo, ".agents", "REVIEW.md"), "T1", "", "run-live", "text", ""); err == nil {
		t.Fatal("expected error integrating IN_PROGRESS task")
	}
	taskStatePath := filepath.Join(telemetry.RunTaskStateDir(repo, "run-live"), "T1.json")
	if _, err := os.Stat(taskStatePath); !os.IsNotExist(err) {
		t.Fatalf("expected no premature task state file %s, err=%v", taskStatePath, err)
	}
}

func TestRetryAndApproveScopePatchDirectlyUnderSharedLock(t *testing.T) {
	repo := t.TempDir()
	planPath := filepath.Join(repo, ".agents", "PLAN.json")
	p := &plan.Plan{
		FeatureBranch: "feat/shared",
		Tasks: []plan.Task{
			{ID: "T1", Wave: 1, Status: plan.StatusBlocked, Title: "blocked", WritableFiles: []string{"a.go"}, LastError: "boom", Attempts: 2},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}

	unlockShared, err := vcs.AcquireSharedOrchestratorLock(repo)
	if err != nil {
		t.Fatalf("AcquireSharedOrchestratorLock: %v", err)
	}
	defer unlockShared()

	queued := false
	deps := subcommandDeps{
		getwd:    func() (string, error) { return repo, nil },
		loadPlan: plan.LoadPlanForRepo,
		savePlan: plan.SavePlan,
		appendControl: func(_ string, _ scheduler.ControlCommand) error {
			queued = true
			return nil
		},
	}

	var out bytes.Buffer
	if err := runApproveScopeWithDeps(&out, planPath, "T1", "b.go", deps); err != nil {
		t.Fatalf("runApproveScopeWithDeps: %v", err)
	}
	if queued {
		t.Fatal("approve-scope should patch directly under shared lock, not queue control.jsonl")
	}
	reloaded, err := plan.LoadPlanForRepo(repo, planPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Tasks[0].Status != plan.StatusTodo || len(reloaded.Tasks[0].WritableFiles) != 2 {
		t.Fatalf("unexpected task after approve-scope: %+v", reloaded.Tasks[0])
	}

	if err := plan.PatchTaskStatusWithLock(planPath, repo, "T1", func(task *plan.Task) {
		task.Status = plan.StatusBlocked
		task.LastError = "err again"
	}); err != nil {
		t.Fatal(err)
	}
	if err := runRetryWithDeps(&out, planPath, true, "T1", deps); err != nil {
		t.Fatalf("runRetryWithDeps: %v", err)
	}
	if queued {
		t.Fatal("retry should patch directly under shared lock, not queue control.jsonl")
	}
	reloaded, err = plan.LoadPlanForRepo(repo, planPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Tasks[0].Status != plan.StatusTodo || reloaded.Tasks[0].Attempts != 0 || reloaded.Tasks[0].LastError != "" {
		t.Fatalf("unexpected task after retry: %+v", reloaded.Tasks[0])
	}
}

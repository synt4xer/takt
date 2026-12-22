package scheduler

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

func TestExitCodeForErrorAndExtractScopeRequest(t *testing.T) {
	if got := ExitCodeForError(nil); got != 0 {
		t.Fatalf("nil => %d, want 0", got)
	}
	if got := ExitCodeForError(errors.New("boom")); got != 1 {
		t.Fatalf("generic => %d, want 1", got)
	}
	if got := ExitCodeForError(fmt.Errorf("%w: T1", ErrTaskBlocked)); got != 2 {
		t.Fatalf("ErrTaskBlocked => %d, want 2", got)
	}
	if got := ExitCodeForError(fmt.Errorf("%w: T1", ErrScopeExpansionRequired)); got != 3 {
		t.Fatalf("ErrScopeExpansionRequired => %d, want 3", got)
	}
	if got := ExitCodeForError(fmt.Errorf("%w: T1", ErrIntegrateFailed)); got != 4 {
		t.Fatalf("ErrIntegrateFailed => %d, want 4", got)
	}
	if got := ExtractScopeRequest("failed\nNEED_FILE: internal/foo.go\n"); got != "internal/foo.go" {
		t.Fatalf("ExtractScopeRequest = %q, want internal/foo.go", got)
	}
}

func TestComputeReadyTasksRespectsLocksAndOverlap(t *testing.T) {
	repo := t.TempDir()
	unlock, err := vcs.AcquireTaskLock(repo, "T1")
	if err != nil {
		t.Fatalf("AcquireTaskLock(T1): %v", err)
	}
	defer unlock()

	p := &plan.Plan{
		FeatureBranch: "feat/ready",
		Tasks: []plan.Task{
			{ID: "T1", Wave: 1, Status: plan.StatusTodo, WritableFiles: []string{"a.go"}},
			{ID: "T2", Wave: 1, Status: plan.StatusTodo, WritableFiles: []string{"a.go"}},
			{ID: "T3", Wave: 1, Status: plan.StatusTodo, WritableFiles: []string{"b.go"}},
			{ID: "T4", Wave: 2, Status: plan.StatusTodo, DependsOn: []string{"T3"}, WritableFiles: []string{"c.go"}},
			{ID: "T5", Wave: 1, Status: plan.StatusDone, WritableFiles: []string{"d.go"}},
			{ID: "T6", Wave: 1, Status: plan.StatusBlocked, WritableFiles: []string{"e.go"}},
		},
	}

	report := ComputeReadyTasks(repo, p, 4)
	if len(report.Running) != 1 || report.Running[0] != "T1" {
		t.Fatalf("Running = %v, want [T1]", report.Running)
	}
	if len(report.Ready) != 1 || report.Ready[0].ID != "T3" {
		t.Fatalf("Ready = %+v, want only [T3] (T2 overlaps T1, T4 waits on T3)", report.Ready)
	}
	if len(report.Done) != 1 || report.Done[0] != "T5" {
		t.Fatalf("Done = %v, want [T5]", report.Done)
	}
	if len(report.Blocked) != 1 || report.Blocked[0] != "T6" {
		t.Fatalf("Blocked = %v, want [T6]", report.Blocked)
	}
}

func TestSingleTaskRetryDoesNotClobberConcurrentTaskUpdate(t *testing.T) {
	repo := t.TempDir()
	planPath := filepath.Join(repo, ".agents", "PLAN.json")
	stalePlan := &plan.Plan{
		FeatureBranch: "feat/concurrent",
		Tasks: []plan.Task{
			{
				ID:            "T1",
				Wave:          1,
				Status:        plan.StatusTodo,
				Title:         "task 1",
				WritableFiles: []string{"a.go"},
			},
			{
				ID:            "T2",
				Wave:          1,
				Status:        plan.StatusTodo,
				Title:         "task 2",
				WritableFiles: []string{"b.go"},
			},
		},
	}
	if err := plan.SavePlan(planPath, stalePlan); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}

	// Simulate another single-task process marking T2 DONE after stalePlan was loaded.
	if err := plan.PatchTaskStatusWithLock(planPath, repo, "T2", func(task *plan.Task) {
		task.Status = plan.StatusDone
		task.CommitHash = "deadbeef"
	}); err != nil {
		t.Fatalf("PatchTaskStatusWithLock(T2): %v", err)
	}

	cfg := RunConfig{
		PlanPath:    planPath,
		TaskID:      "T1",
		Runner:      "nonexistent",
		Concurrency: 1,
	}
	var mu sync.Mutex
	_, _, _, _, _ = executeTaskWithRetriesPhases(
		context.Background(),
		repo,
		repo,
		stalePlan,
		stalePlan.Tasks[0],
		cfg,
		"",
		&mu,
		planPath,
		0,
		worker.NewRateLimiter(1),
		nil,
		worker.NewRegistry(),
		nil,
	)

	reloaded, err := plan.LoadPlanForRepo(repo, planPath)
	if err != nil {
		t.Fatalf("LoadPlanForRepo: %v", err)
	}
	var t2 plan.Task
	for _, task := range reloaded.Tasks {
		if task.ID == "T2" {
			t2 = task
		}
	}
	if t2.Status != plan.StatusDone || t2.CommitHash != "deadbeef" {
		t.Fatalf("T2 clobbered by single-task retry: got status=%s hash=%s, want DONE/deadbeef", t2.Status, t2.CommitHash)
	}
}

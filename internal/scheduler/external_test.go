package scheduler

import (
	"errors"
	"fmt"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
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

package plan

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestPatchTaskStatusWithLockConcurrent(t *testing.T) {
	repo := t.TempDir()
	planPath := filepath.Join(repo, ".agents", "PLAN.json")

	const count = 8
	tasks := make([]Task, count)
	for i := range count {
		tasks[i] = Task{
			ID:     fmt.Sprintf("T%d", i+1),
			Wave:   1,
			Status: StatusTodo,
		}
	}
	if err := SavePlan(planPath, &Plan{FeatureBranch: "feat/patch", Tasks: tasks}); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := range count {
		wg.Add(1)
		id := fmt.Sprintf("T%d", i+1)
		hash := fmt.Sprintf("abc00%d", i+1)
		go func() {
			defer wg.Done()
			if err := PatchTaskStatusWithLock(planPath, repo, id, func(task *Task) {
				task.Status = StatusDone
				task.Attempts = 1
				task.CommitHash = hash
			}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("PatchTaskStatusWithLock failed: %v", err)
	}

	loaded, err := LoadPlan(planPath)
	if err != nil {
		t.Fatalf("LoadPlan: %v", err)
	}
	for i, task := range loaded.Tasks {
		wantHash := fmt.Sprintf("abc00%d", i+1)
		if task.Status != StatusDone || task.Attempts != 1 || task.CommitHash != wantHash {
			t.Errorf("task %s = {status:%s attempts:%d hash:%s}, want DONE/1/%s", task.ID, task.Status, task.Attempts, task.CommitHash, wantHash)
		}
	}
}

func TestResetTaskInProgressIsScoped(t *testing.T) {
	repo := t.TempDir()
	planPath := filepath.Join(repo, ".agents", "PLAN.json")
	p := &Plan{
		FeatureBranch: "feat/scoped-reset",
		Tasks: []Task{
			{ID: "T1", Wave: 1, Status: StatusInProgress},
			{ID: "T2", Wave: 1, Status: StatusInProgress},
			{ID: "T3", Wave: 1, Status: StatusDone},
		},
	}
	if err := SavePlan(planPath, p); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}

	if err := ResetTaskInProgress(planPath, repo, "T1"); err != nil {
		t.Fatalf("ResetTaskInProgress(T1): %v", err)
	}

	loaded, err := LoadPlan(planPath)
	if err != nil {
		t.Fatalf("LoadPlan: %v", err)
	}
	if loaded.Tasks[0].Status != StatusTodo {
		t.Fatalf("T1 status = %s, want TODO", loaded.Tasks[0].Status)
	}
	if loaded.Tasks[1].Status != StatusInProgress {
		t.Fatalf("T2 status = %s, want IN_PROGRESS (must not be reset)", loaded.Tasks[1].Status)
	}
	if loaded.Tasks[2].Status != StatusDone {
		t.Fatalf("T3 status = %s, want DONE", loaded.Tasks[2].Status)
	}
}

func TestPatchTaskStatusWithLockNotFound(t *testing.T) {
	repo := t.TempDir()
	planPath := filepath.Join(repo, ".agents", "PLAN.json")
	if err := SavePlan(planPath, &Plan{FeatureBranch: "feat/x", Tasks: []Task{{ID: "T1", Wave: 1, Status: StatusTodo}}}); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}
	if err := PatchTaskStatusWithLock(planPath, repo, "T99", func(task *Task) {}); err == nil {
		t.Fatal("expected error for missing task ID")
	}
}

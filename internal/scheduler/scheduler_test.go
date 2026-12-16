package scheduler

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
)

func TestSelectReadyDAGTasks(t *testing.T) {
	tasks := []plan.Task{
		{ID: "T1", Status: plan.StatusDone, WritableFiles: []string{"a.go"}},
		{ID: "T2", Status: plan.StatusTodo, DependsOn: []string{"T1"}, WritableFiles: []string{"b.go"}},
		{ID: "T3", Status: plan.StatusTodo, DependsOn: []string{"T1"}, WritableFiles: []string{"b.go"}},
		{ID: "T4", Status: plan.StatusTodo, DependsOn: []string{"T2"}, WritableFiles: []string{"c.go"}},
		{ID: "T5", Status: plan.StatusTodo, WritableFiles: []string{"d.go"}},
	}

	ready := SelectReadyDAGTasks(tasks, map[string]bool{}, len(tasks), func(selected []plan.Task, cand plan.Task) bool {
		return !plan.OverlapsAnyTask(cand, selected)
	})
	if len(ready) != 2 || tasks[ready[0]].ID != "T2" || tasks[ready[1]].ID != "T5" {
		t.Fatalf("unexpected ready tasks: %v", ready)
	}
}

func TestSelectReadyDAGTasksBlockedBranchIsolation(t *testing.T) {
	tasks := []plan.Task{
		{ID: "T1", Status: plan.StatusBlocked, WritableFiles: []string{"a.go"}},
		{ID: "T2", Status: plan.StatusTodo, DependsOn: []string{"T1"}, WritableFiles: []string{"b.go"}},
		{ID: "T3", Status: plan.StatusTodo, WritableFiles: []string{"c.go"}},
	}

	ready := SelectReadyDAGTasks(tasks, map[string]bool{}, len(tasks), func(selected []plan.Task, cand plan.Task) bool {
		return !plan.OverlapsAnyTask(cand, selected)
	})
	if len(ready) != 1 || tasks[ready[0]].ID != "T3" {
		t.Fatalf("expected only independent branch T3 to be ready, got %v", ready)
	}
}

func TestDAGCriticalPathPriority(t *testing.T) {
	tasks := []plan.Task{
		{ID: "LEAF", Status: plan.StatusTodo, WritableFiles: []string{"leaf.go"}},
		{ID: "ROOT", Status: plan.StatusTodo, WritableFiles: []string{"root.go"}},
		{ID: "MID", Status: plan.StatusTodo, DependsOn: []string{"ROOT"}, WritableFiles: []string{"mid.go"}},
		{ID: "END", Status: plan.StatusTodo, DependsOn: []string{"MID"}, WritableFiles: []string{"end.go"}},
	}
	ready := SelectReadyDAGTasks(tasks, map[string]bool{}, len(tasks), func(selected []plan.Task, cand plan.Task) bool {
		return !plan.OverlapsAnyTask(cand, selected)
	})
	if len(ready) != 2 || tasks[ready[0]].ID != "ROOT" || tasks[ready[1]].ID != "LEAF" {
		t.Fatalf("expected ROOT (critical path 3) before LEAF (critical path 1), got %v", ready)
	}
}

func TestSelectReadyDAGTasksWithScoresParity(t *testing.T) {
	tasks := []plan.Task{
		{ID: "LEAF", Status: plan.StatusTodo, WritableFiles: []string{"leaf.go"}},
		{ID: "ROOT", Status: plan.StatusTodo, WritableFiles: []string{"root.go"}},
		{ID: "MID", Status: plan.StatusTodo, DependsOn: []string{"ROOT"}, WritableFiles: []string{"mid.go"}},
		{ID: "END", Status: plan.StatusTodo, DependsOn: []string{"MID"}, WritableFiles: []string{"end.go"}},
	}
	critDepth, fanOut := ComputeDAGPriorityScores(tasks)
	got := SelectReadyDAGTasksWithScores(tasks, map[string]bool{}, len(tasks), critDepth, fanOut, func(selected []plan.Task, cand plan.Task) bool {
		return !plan.OverlapsAnyTask(cand, selected)
	})
	want := SelectReadyDAGTasks(tasks, map[string]bool{}, len(tasks), func(selected []plan.Task, cand plan.Task) bool {
		return !plan.OverlapsAnyTask(cand, selected)
	})
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("score parity mismatch: got=%v want=%v", got, want)
	}
}

func TestMarkTasksInProgressBatchesSave(t *testing.T) {
	planPath := filepath.Join(t.TempDir(), "plan.json")
	p := &plan.Plan{
		Tasks: []plan.Task{
			{ID: "T1", Status: plan.StatusTodo},
			{ID: "T2", Status: plan.StatusTodo},
			{ID: "T3", Status: plan.StatusTodo},
		},
	}
	var mu sync.Mutex
	snapshots := markTasksInProgress(planPath, p, &mu, []int{0, 2})
	if len(snapshots) != 2 {
		t.Fatalf("expected 2 snapshots, got %d", len(snapshots))
	}
	if p.Tasks[0].Status != plan.StatusInProgress || p.Tasks[1].Status != plan.StatusTodo || p.Tasks[2].Status != plan.StatusInProgress {
		t.Fatalf("unexpected in-memory statuses: %+v", p.Tasks)
	}
	loaded, err := plan.LoadPlan(planPath)
	if err != nil {
		t.Fatalf("LoadPlan failed: %v", err)
	}
	if loaded.Tasks[0].Status != plan.StatusInProgress || loaded.Tasks[1].Status != plan.StatusTodo || loaded.Tasks[2].Status != plan.StatusInProgress {
		t.Fatalf("unexpected persisted statuses: %+v", loaded.Tasks)
	}
	if empty := markTasksInProgress(planPath, p, &mu, nil); len(empty) != 0 {
		t.Fatalf("expected empty snapshots for empty indices, got %d", len(empty))
	}
}

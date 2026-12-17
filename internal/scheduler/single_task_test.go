package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/worker"
)

func TestRunSingleTask_TableDriven(t *testing.T) {
	t.Run("unknown task id returns error", func(t *testing.T) {
		repo := initSchedulerTestGitRepo(t)
		planPath := filepath.Join(repo, "PLAN.json")
		p := &plan.Plan{
			Tasks: []plan.Task{{ID: "T1", Status: plan.StatusTodo, WritableFiles: []string{"a.txt"}}},
		}
		err := RunSingleTask(context.Background(), repo, RunConfig{PlanPath: planPath, TaskID: "MISSING", Concurrency: 1}, p, "", nil, nil, "run-1", nil)
		if err == nil {
			t.Fatal("expected error for missing task ID")
		}
	})

	t.Run("cancelled context resets in-progress and returns interrupted", func(t *testing.T) {
		repo := initSchedulerTestGitRepo(t)
		planPath := filepath.Join(repo, "PLAN.json")
		p := &plan.Plan{
			Tasks: []plan.Task{{ID: "T1", Status: plan.StatusInProgress, WritableFiles: []string{"a.txt"}}},
		}
		if err := plan.SavePlan(planPath, p); err != nil {
			t.Fatalf("SavePlan: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := RunSingleTask(ctx, repo, RunConfig{PlanPath: planPath, TaskID: "T1", Concurrency: 1}, p, "", nil, nil, "run-1", nil)
		if err == nil || !strings.Contains(err.Error(), "interrupted") {
			t.Fatalf("expected interrupted error, got %v", err)
		}
	})

	t.Run("executes single task with stub worker and integrates", func(t *testing.T) {
		repo := initSchedulerTestGitRepo(t)
		planPath := filepath.Join(repo, "PLAN.json")
		p := &plan.Plan{
			Runner:     "stub",
			WaveChecks: []string{"test -f a.txt"},
			Tasks: []plan.Task{
				{
					ID:                 "T1",
					Title:              "Create a.txt",
					Wave:               1,
					Status:             plan.StatusTodo,
					CommitMessage:      "feat: create a.txt",
					WritableFiles:      []string{"a.txt"},
					Requirements:       []string{"create a.txt"},
					AcceptanceCriteria: []string{"a.txt exists"},
					TargetedChecks:     []string{"test -f a.txt"},
				},
			},
		}
		if err := plan.SavePlan(planPath, p); err != nil {
			t.Fatalf("SavePlan: %v", err)
		}
		reg := worker.NewRegistry()
		reg.Register(&stubWorkerAdapter{
			name: "stub",
			fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
				if err := os.WriteFile(filepath.Join(req.WorkDir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
					return worker.RunResult{}, err
				}
				return worker.RunResult{Usage: worker.UsageMetrics{Input: 10, Output: 5}}, nil
			},
		})
		tracker := ui.NewStatusTracker(filepath.Join(repo, ".agents", "status.json"), "main", []ui.TaskInit{{ID: "T1", Wave: 1}}, plan.MaxAttempts)
		cfg := RunConfig{
			PlanPath:    planPath,
			ReviewPath:  filepath.Join(repo, ".agents", "REVIEW.md"),
			TaskID:      "T1",
			Concurrency: 1,
			Runner:      "stub",
			Timeout:     10 * time.Second,
		}
		if err := RunSingleTask(context.Background(), repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, tracker, "run-single", reg); err != nil {
			t.Fatalf("RunSingleTask failed: %v", err)
		}
		if p.Tasks[0].Status != plan.StatusDone {
			t.Fatalf("expected T1 DONE, got %s", p.Tasks[0].Status)
		}
		if _, err := os.Stat(filepath.Join(repo, "a.txt")); err != nil {
			t.Fatalf("expected a.txt integrated into repo: %v", err)
		}
	})
}

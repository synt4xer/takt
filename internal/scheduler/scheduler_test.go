package scheduler

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/worker"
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

type stubWorkerAdapter struct {
	name string
	fn   func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error)
}

func (s *stubWorkerAdapter) Name() string       { return s.name }
func (s *stubWorkerAdapter) BinaryName() string { return s.name }
func (s *stubWorkerAdapter) Run(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
	return s.fn(ctx, req)
}

func TestExecuteTaskWithRetriesEscalationAndFailFast(t *testing.T) {
	// Test 1: fail-fast on non-retryable error when no fallback runner exists
	tmp := t.TempDir()
	planPath := filepath.Join(tmp, "PLAN.json")
	reg := worker.NewRegistry()
	calls := 0
	reg.Register(&stubWorkerAdapter{
		name: "primary",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			calls++
			return worker.RunResult{RawOutput: "401 Unauthorized"}, errors.New("exit status 1")
		},
	})
	p := &plan.Plan{
		Model:  "m1",
		Runner: "primary",
		Tasks: []plan.Task{
			{ID: "T1", Title: "Fail fast", WritableFiles: []string{"a.txt"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"a"}, TargetedChecks: []string{"true"}},
		},
	}
	var mu sync.Mutex
	tracker := ui.NewStatusTracker(filepath.Join(tmp, "status.json"), "feat/test", []ui.TaskInit{{ID: "T1"}}, plan.MaxAttempts)
	_, updated, _, err := ExecuteTaskWithRetries(context.Background(), tmp, tmp, p, p.Tasks[0], RunConfig{Runner: "primary"}, "", &mu, planPath, 0, nil, tracker, reg)
	if err == nil || !strings.Contains(err.Error(), "non-retryable") {
		t.Fatalf("expected non-retryable error, got %v", err)
	}
	if calls != 1 || updated.Attempts != 1 {
		t.Fatalf("expected fast-fail after 1 attempt, got calls=%d attempts=%d", calls, updated.Attempts)
	}

	// Test 2: escalate from primary to fallback runner and include previous error in retry handoff
	repo2 := t.TempDir()
	wt2 := t.TempDir()
	planPath2 := filepath.Join(repo2, "PLAN.json")
	if err := exec.Command("git", "-C", wt2, "init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	var prompts []string
	var models []string
	reg2 := worker.NewRegistry()
	reg2.Register(&stubWorkerAdapter{
		name: "primary",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			prompts = append(prompts, req.Prompt)
			models = append(models, req.Model)
			return worker.RunResult{RawOutput: "compile failed: undefined foo"}, errors.New("exit status 1")
		},
	})
	reg2.Register(&stubWorkerAdapter{
		name: "fallback",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			prompts = append(prompts, req.Prompt)
			models = append(models, req.Model)
			if err := os.WriteFile(filepath.Join(req.WorkDir, "a.txt"), []byte("ok\n"), 0o644); err != nil {
				return worker.RunResult{}, err
			}
			return worker.RunResult{RawOutput: "done"}, nil
		},
	})
	p2 := &plan.Plan{
		Model:          "m-fast",
		Runner:         "primary",
		FallbackRunner: "fallback",
		FallbackModel:  "m-strong",
		Tasks: []plan.Task{
			{ID: "T2", Title: "Escalate", WritableFiles: []string{"a.txt"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"a"}, TargetedChecks: []string{"test -f a.txt"}},
		},
	}
	tracker2 := ui.NewStatusTracker(filepath.Join(repo2, "status.json"), "feat/test", []ui.TaskInit{{ID: "T2"}}, plan.MaxAttempts)
	changed, updated2, _, err2 := ExecuteTaskWithRetries(context.Background(), repo2, wt2, p2, p2.Tasks[0], RunConfig{Runner: "primary"}, "", &mu, planPath2, 0, nil, tracker2, reg2)
	if err2 != nil {
		t.Fatalf("expected escalation to succeed, got %v", err2)
	}
	if updated2.Attempts != 2 || len(changed) != 1 {
		t.Fatalf("expected 2 attempts and 1 changed file, got attempts=%d changed=%v", updated2.Attempts, changed)
	}
	if len(models) != 2 || models[0] != "m-fast" || models[1] != "m-strong" {
		t.Fatalf("unexpected models per attempt: %v", models)
	}
	if len(prompts) != 2 || !strings.Contains(prompts[1], "Previous Failure Summary") || !strings.Contains(prompts[1], "undefined foo") {
		t.Fatalf("expected retry handoff prompt to include previous error summary")
	}
}

func TestResolveRateLimitThreshold(t *testing.T) {
	t.Setenv("TAKT_RATE_LIMIT_THRESHOLD", "")
	if got := resolveRateLimitThreshold(RunConfig{}); got != worker.DefaultRateLimitEscalationThreshold {
		t.Fatalf("expected default threshold %d, got %d", worker.DefaultRateLimitEscalationThreshold, got)
	}
	t.Setenv("TAKT_RATE_LIMIT_THRESHOLD", "5")
	if got := resolveRateLimitThreshold(RunConfig{}); got != 5 {
		t.Fatalf("expected env threshold 5, got %d", got)
	}
	if got := resolveRateLimitThreshold(RunConfig{RateLimitThreshold: 3}); got != 3 {
		t.Fatalf("expected config threshold 3, got %d", got)
	}
}

func TestExecuteTaskWithRetries429EscalatesToFallbackRunner(t *testing.T) {
	repo := t.TempDir()
	wt := t.TempDir()
	planPath := filepath.Join(repo, "PLAN.json")
	if err := exec.Command("git", "-C", wt, "init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	var mu sync.Mutex
	var runners []string
	reg := worker.NewRegistry()
	reg.Register(&stubWorkerAdapter{
		name: "primary",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			runners = append(runners, "primary")
			return worker.RunResult{RawOutput: "HTTP 429 Too Many Requests"}, errors.New("exit status 1")
		},
	})
	reg.Register(&stubWorkerAdapter{
		name: "fallback",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			runners = append(runners, "fallback")
			if err := os.WriteFile(filepath.Join(req.WorkDir, "a.txt"), []byte("ok\n"), 0o644); err != nil {
				return worker.RunResult{}, err
			}
			return worker.RunResult{RawOutput: "done"}, nil
		},
	})
	p := &plan.Plan{
		Model:          "m1",
		Runner:         "primary",
		FallbackRunner: "fallback",
		Tasks: []plan.Task{
			{ID: "T429", Title: "Escalate on 429", WritableFiles: []string{"a.txt"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"a"}, TargetedChecks: []string{"test -f a.txt"}},
		},
	}
	tracker := ui.NewStatusTracker(filepath.Join(repo, "status.json"), "feat/test", []ui.TaskInit{{ID: "T429"}}, plan.MaxAttempts)
	limiter := worker.NewRateLimiter(2)
	changed, updated, _, err := ExecuteTaskWithRetries(
		context.Background(), repo, wt, p, p.Tasks[0],
		RunConfig{Runner: "primary", RateLimitThreshold: 1},
		"", &mu, planPath, 0, limiter, tracker, reg,
	)
	if err != nil {
		t.Fatalf("expected fallback runner to succeed, got %v", err)
	}
	if updated.Attempts != 2 || len(changed) != 1 {
		t.Fatalf("expected 2 attempts and 1 changed file, got attempts=%d changed=%v", updated.Attempts, changed)
	}
	if strings.Join(runners, ",") != "primary,fallback" {
		t.Fatalf("expected primary then fallback runner, got %v", runners)
	}
	if limiter.CooldownUntilForRunner("primary").IsZero() {
		t.Fatal("expected primary runner to retain its 429 cooldown")
	}
	if got := limiter.ActiveLimitForRunner("fallback"); got != 2 {
		t.Fatalf("expected fallback runner active limit untouched at 2, got %d", got)
	}
	if got := limiter.ConsecutiveRateLimits("fallback"); got != 0 {
		t.Fatalf("expected fallback runner consecutive 429 count 0, got %d", got)
	}
}

func TestExecuteTaskWithRetries429EscalatesEscalationChain(t *testing.T) {
	repo := t.TempDir()
	wt := t.TempDir()
	planPath := filepath.Join(repo, "PLAN.json")
	if err := exec.Command("git", "-C", wt, "init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	var mu sync.Mutex
	var runners []string
	reg := worker.NewRegistry()
	reg.Register(&stubWorkerAdapter{
		name: "primary",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			runners = append(runners, "primary")
			return worker.RunResult{RawOutput: "429 rate limit exceeded"}, errors.New("exit status 1")
		},
	})
	reg.Register(&stubWorkerAdapter{
		name: "chain-a",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			runners = append(runners, "chain-a")
			return worker.RunResult{RawOutput: "429 rate limit exceeded"}, errors.New("exit status 1")
		},
	})
	reg.Register(&stubWorkerAdapter{
		name: "chain-b",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			runners = append(runners, "chain-b")
			if err := os.WriteFile(filepath.Join(req.WorkDir, "a.txt"), []byte("ok\n"), 0o644); err != nil {
				return worker.RunResult{}, err
			}
			return worker.RunResult{RawOutput: "done"}, nil
		},
	})
	p := &plan.Plan{
		Model:  "m1",
		Runner: "primary",
		EscalationChain: []plan.EscalationTarget{
			{Runner: "chain-a"},
			{Runner: "chain-b"},
		},
		Tasks: []plan.Task{
			{ID: "T429C", Title: "Escalate chain on 429", WritableFiles: []string{"a.txt"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"a"}, TargetedChecks: []string{"test -f a.txt"}},
		},
	}
	tracker := ui.NewStatusTracker(filepath.Join(repo, "status.json"), "feat/test", []ui.TaskInit{{ID: "T429C"}}, plan.MaxAttempts)
	changed, updated, _, err := ExecuteTaskWithRetries(
		context.Background(), repo, wt, p, p.Tasks[0],
		RunConfig{Runner: "primary", RateLimitThreshold: 1},
		"", &mu, planPath, 0, worker.NewRateLimiter(1), tracker, reg,
	)
	if err != nil {
		t.Fatalf("expected escalation chain to succeed, got %v", err)
	}
	if updated.Attempts != 3 || len(changed) != 1 {
		t.Fatalf("expected 3 attempts and 1 changed file, got attempts=%d changed=%v", updated.Attempts, changed)
	}
	if strings.Join(runners, ",") != "primary,chain-a,chain-b" {
		t.Fatalf("unexpected escalation sequence: %v", runners)
	}
}

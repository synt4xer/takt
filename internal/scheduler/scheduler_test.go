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
	"time"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/worker"
)

// TestMain defaults context packing off for this package's tests unless the
// caller sets TAKT_CONTEXT_PACK_MODE explicitly: packed/writable preloads
// re-read files from disk on every attempt, which breaks the stable-baseline
// prompt contract asserted by TestExecuteTaskWithRetriesStableBaselineAndSingleError.
func TestMain(m *testing.M) {
	if _, ok := os.LookupEnv("TAKT_CONTEXT_PACK_MODE"); !ok {
		os.Setenv("TAKT_CONTEXT_PACK_MODE", "off")
	}
	os.Exit(m.Run())
}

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

func TestSelectReadyDAGTasksWithScoresDefersOverlapWithRunningTask(t *testing.T) {
	tasks := []plan.Task{
		{ID: "T1", Status: plan.StatusInProgress, WritableFiles: []string{"internal/*.go"}},
		{ID: "T2", Status: plan.StatusTodo, WritableFiles: []string{"./internal/foo.go"}},
		{ID: "T3", Status: plan.StatusTodo, WritableFiles: []string{"internal/bar.go"}},
		{ID: "T4", Status: plan.StatusTodo, WritableFiles: []string{"cmd/main.go"}},
	}
	critDepth, fanOut := ComputeDAGPriorityScores(tasks)
	ready := SelectReadyDAGTasksWithScores(tasks, map[string]bool{"T1": true}, len(tasks), critDepth, fanOut, func(selected []plan.Task, cand plan.Task) bool {
		return !plan.OverlapsAnyTask(cand, selected)
	})
	if len(ready) != 1 || tasks[ready[0]].ID != "T4" {
		t.Fatalf("expected only disjoint T4 while T1 is running, got %v", ready)
	}

	ready = SelectReadyDAGTasksWithScores(tasks, map[string]bool{}, len(tasks), critDepth, fanOut, func(selected []plan.Task, cand plan.Task) bool {
		return !plan.OverlapsAnyTask(cand, selected)
	})
	if len(ready) != 3 {
		t.Fatalf("expected T2, T3, T4 ready after T1 finishes, got %v", ready)
	}
}

func TestPathsOverlapNormalizedAndGlob(t *testing.T) {
	tests := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{name: "tilde normalized exact", a: "./a/b.go", b: "a/b.go", want: true},
		{name: "redundant slashes", a: "a//b.go", b: "a/b.go", want: true},
		{name: "parent segment", a: "a/./b.go", b: "a/b.go", want: true},
		{name: "directory normalized", a: "./internal/", b: "internal/gate/gate.go", want: true},
		{name: "directory vs glob", a: "internal/", b: "internal/*.go", want: true},
		{name: "glob vs concrete", a: "internal/*.go", b: "internal/foo.go", want: true},
		{name: "concrete vs glob", a: "internal/foo.go", b: "internal/*.go", want: true},
		{name: "normalized glob vs concrete", a: "./internal/*.go", b: "internal/foo.go", want: true},
		{name: "glob extension mismatch", a: "internal/*.go", b: "internal/foo.txt", want: false},
		{name: "glob does not cross directory", a: "internal/*.go", b: "internal/sub/foo.go", want: false},
		{name: "glob vs glob overlap", a: "internal/*.go", b: "internal/foo*.go", want: true},
		{name: "glob vs glob disjoint", a: "internal/a*.go", b: "internal/b*.go", want: false},
		{name: "doublestar nested", a: "internal/**/*.go", b: "internal/foo/bar.go", want: true},
		{name: "doublestar zero segments", a: "internal/**/*.go", b: "internal/foo.go", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := plan.PathsOverlap(tc.a, tc.b); got != tc.want {
				t.Fatalf("PathsOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

func TestOverlapsAnyTaskNormalizedAndGlob(t *testing.T) {
	others := []plan.Task{
		{ID: "T1", WritableFiles: []string{"./internal/*.go"}},
	}
	if !plan.OverlapsAnyTask(plan.Task{ID: "T2", WritableFiles: []string{"internal/foo.go"}}, others) {
		t.Fatal("expected glob overlap with concrete path")
	}
	if plan.OverlapsAnyTask(plan.Task{ID: "T2", WritableFiles: []string{"cmd/main.go"}}, others) {
		t.Fatal("expected disjoint concrete path not to overlap")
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

func TestSelectReadyDAGTasksWithScoresLPTTieBreak(t *testing.T) {
	tasks := []plan.Task{
		{ID: "T-FAST", Status: plan.StatusTodo, WritableFiles: []string{"internal/fast/a.go"}},
		{ID: "T-SLOW", Status: plan.StatusTodo, WritableFiles: []string{"internal/slow/b.go"}},
	}
	critDepth, fanOut := ComputeDAGPriorityScores(tasks)
	canRunTogether := func(selected []plan.Task, cand plan.Task) bool {
		return !plan.OverlapsAnyTask(cand, selected)
	}
	pkgP75 := map[string]float64{
		"internal/fast": 10,
		"internal/slow": 120,
	}

	ready := SelectReadyDAGTasksWithScores(tasks, map[string]bool{}, len(tasks), critDepth, fanOut, canRunTogether, pkgP75)
	if len(ready) != 2 || tasks[ready[0]].ID != "T-SLOW" || tasks[ready[1]].ID != "T-FAST" {
		t.Fatalf("expected historically slower T-SLOW before T-FAST, got %v", ready)
	}

	readyNoLPT := SelectReadyDAGTasksWithScores(tasks, map[string]bool{}, len(tasks), critDepth, fanOut, canRunTogether)
	if len(readyNoLPT) != 2 || tasks[readyNoLPT[0]].ID != "T-FAST" {
		t.Fatalf("expected deterministic ID order without LPT history, got %v", readyNoLPT)
	}

	readyLPT := SelectReadyDAGTasksWithLPT(tasks, map[string]bool{}, 1, pkgP75, canRunTogether)
	if len(readyLPT) != 1 || tasks[readyLPT[0]].ID != "T-SLOW" {
		t.Fatalf("expected SelectReadyDAGTasksWithLPT to pick T-SLOW first, got %v", readyLPT)
	}
}

func TestControlPollerOffsetAndIncompleteLine(t *testing.T) {
	repo := t.TempDir()
	if err := AppendControlCommand(repo, ControlCommand{Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	if err := AppendControlCommand(repo, ControlCommand{Action: "approve-scope", TaskID: "T1", File: "./b.go"}); err != nil {
		t.Fatal(err)
	}
	poller := newControlPoller(repo)
	cmds, err := poller.Poll()
	if err != nil || len(cmds) != 2 {
		t.Fatalf("poll=%v %+v", err, cmds)
	}
	// incomplete line not consumed
	f, _ := os.OpenFile(ControlFilePath(repo), os.O_APPEND|os.O_WRONLY, 0644)
	_, _ = f.WriteString(`{"action":"resume"`)
	_ = f.Close()
	cmds, _ = poller.Poll()
	if len(cmds) != 0 {
		t.Fatalf("incomplete consumed: %+v", cmds)
	}
	f, _ = os.OpenFile(ControlFilePath(repo), os.O_APPEND|os.O_WRONLY, 0644)
	_, _ = f.WriteString("}\n")
	_ = f.Close()
	cmds, _ = poller.Poll()
	if len(cmds) != 1 || cmds[0].Action != "resume" {
		t.Fatalf("resume poll=%+v", cmds)
	}
	cmds, _ = poller.Poll()
	if len(cmds) != 0 {
		t.Fatalf("duplicate poll: %+v", cmds)
	}
}

func TestApplyControlCommandsApproveAndRetry(t *testing.T) {
	p := &plan.Plan{Tasks: []plan.Task{
		{ID: "T1", Status: plan.StatusBlocked, WritableFiles: []string{"a.go"}},
		{ID: "T2", Status: plan.StatusBlocked, WritableFiles: []string{"c.go"}},
	}}
	state := &controlState{}
	applyControlCommands(p, []ControlCommand{
		{Action: "approve-scope", TaskID: "T1", File: "./b.go"},
		{Action: "retry", TaskID: "T2"},
		{Action: "pause"},
	}, map[int]bool{}, state)
	if p.Tasks[0].Status != plan.StatusTodo || len(p.Tasks[0].WritableFiles) != 2 || p.Tasks[0].WritableFiles[1] != "b.go" {
		t.Fatalf("approve: %+v", p.Tasks[0])
	}
	if p.Tasks[1].Status != plan.StatusTodo {
		t.Fatalf("retry: %+v", p.Tasks[1])
	}
	if !state.isPaused() {
		t.Fatal("expected paused")
	}
	applyControlCommands(p, []ControlCommand{{Action: "resume"}}, map[int]bool{}, state)
	if state.isPaused() {
		t.Fatal("expected resumed")
	}
}

func TestRunDAGControlPauseResumeAndApproveScopeLive(t *testing.T) {
	t.Setenv("TAKT_NO_CHECK_CACHE", "1")
	repo := initSchedulerTestGitRepo(t)
	planPath := filepath.Join(repo, "PLAN.json")
	p := &plan.Plan{Runner: "stub", Tasks: []plan.Task{
		{ID: "T1", Title: "Task 1", Wave: 1, Status: plan.StatusTodo, CommitMessage: "feat: task 1", WritableFiles: []string{"f1.txt"}, TargetedChecks: []string{"true"}},
		{ID: "T2", Title: "Task 2", Wave: 1, DependsOn: []string{"T1"}, Status: plan.StatusBlocked, CommitMessage: "feat: task 2", WritableFiles: []string{"f2.txt"}, TargetedChecks: []string{"true"}},
	}}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}
	reg := worker.NewRegistry()
	started := make(chan string, 4)
	reg.Register(&stubWorkerAdapter{name: "stub", fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
		started <- req.TaskID
		target := "f1.txt"
		if req.TaskID == "T2" {
			target = "f2.txt"
		}
		if err := os.WriteFile(filepath.Join(req.WorkDir, target), []byte("x\n"), 0644); err != nil {
			return worker.RunResult{}, err
		}
		return worker.RunResult{Usage: worker.UsageMetrics{Input: 10}}, nil
	}})
	cfg := RunConfig{PlanPath: planPath, ReviewPath: filepath.Join(repo, ".agents", "REVIEW.md"), Concurrency: 1, Runner: "stub", Timeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunDAG(context.Background(), repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, nil, "run-control", reg)
	}()
	// wait T1 started then pause + approve T2 live
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("T1 not started")
	}
	if err := AppendControlCommand(repo, ControlCommand{Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	if err := AppendControlCommand(repo, ControlCommand{Action: "approve-scope", TaskID: "T2", File: "f2extra.txt"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := AppendControlCommand(repo, ControlCommand{Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("RunDAG: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("RunDAG timed out")
	}
	if p.Tasks[1].Status != plan.StatusDone {
		t.Fatalf("T2 status=%s", p.Tasks[1].Status)
	}
	found := false
	for _, f := range p.Tasks[1].WritableFiles {
		if f == "f2extra.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("approve-scope file missing: %v", p.Tasks[1].WritableFiles)
	}
}

func TestRunDAGMaxTokensCircuitBreaker(t *testing.T) {
	t.Setenv("TAKT_NO_CHECK_CACHE", "1")
	repo := initSchedulerTestGitRepo(t)
	planPath := filepath.Join(repo, "PLAN.json")
	p := &plan.Plan{Runner: "stub", Tasks: []plan.Task{
		{ID: "T1", Title: "Task 1", Wave: 1, Status: plan.StatusTodo, CommitMessage: "feat: task 1", WritableFiles: []string{"f1.txt"}, TargetedChecks: []string{"true"}},
		{ID: "T2", Title: "Task 2", Wave: 1, DependsOn: []string{"T1"}, Status: plan.StatusTodo, CommitMessage: "feat: task 2", WritableFiles: []string{"f2.txt"}, TargetedChecks: []string{"true"}},
	}}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}
	reg := worker.NewRegistry()
	reg.Register(&stubWorkerAdapter{name: "stub", fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
		target := "f1.txt"
		if req.TaskID == "T2" {
			target = "f2.txt"
		}
		if err := os.WriteFile(filepath.Join(req.WorkDir, target), []byte("x\n"), 0644); err != nil {
			return worker.RunResult{}, err
		}
		return worker.RunResult{Usage: worker.UsageMetrics{Input: 100, Output: 50}}, nil
	}})
	cfg := RunConfig{PlanPath: planPath, ReviewPath: filepath.Join(repo, ".agents", "REVIEW.md"), Concurrency: 1, Runner: "stub", Timeout: 10 * time.Second}
	ctx := WithMaxTokens(context.Background(), 100)
	err := RunDAG(ctx, repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, nil, "run-maxtokens", reg)
	if err == nil || !strings.Contains(err.Error(), "max tokens") {
		t.Fatalf("expected max-tokens error, got %v", err)
	}
	if p.Tasks[1].Status != plan.StatusTodo {
		t.Fatalf("T2 should not launch, status=%s", p.Tasks[1].Status)
	}
}

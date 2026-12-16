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
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

func initSchedulerTestGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	cmds := [][]string{
		{"git", "-C", repo, "init"},
		{"git", "-C", repo, "config", "user.email", "test@example.com"},
		{"git", "-C", repo, "config", "user.name", "Test User"},
	}
	for _, args := range cmds {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v (%s)", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".agents/\n.worktrees/\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	for _, args := range [][]string{
		{"git", "-C", repo, "add", "README.md", ".gitignore"},
		{"git", "-C", repo, "commit", "-m", "init"},
	} {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v (%s)", args, err, string(out))
		}
	}
	return repo
}

func TestBuildRetryHandoffContext_TableDriven(t *testing.T) {
	wt := initSchedulerTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(wt, "README.md"), []byte("init\nmodified line\n"), 0o644); err != nil {
		t.Fatalf("modify README: %v", err)
	}

	cases := []struct {
		name        string
		attempt     int
		errCategory string
		prevErr     string
		wantSubstrs []string
		omitSubstrs []string
	}{
		{
			name:        "basic without error",
			attempt:     2,
			errCategory: "",
			prevErr:     "",
			wantSubstrs: []string{"## Retry Handoff (Attempt 2)", "Current Worktree Diff Stat:", "Current Worktree Patch Tail:", "README.md"},
			omitSubstrs: []string{"Classified Failure Category:", "Previous Failure Summary:"},
		},
		{
			name:        "with category and error",
			attempt:     3,
			errCategory: "compile_error",
			prevErr:     "line1\nline2: undefined foo",
			wantSubstrs: []string{"## Retry Handoff (Attempt 3)", "Classified Failure Category: `compile_error`", "Previous Failure Summary:", "undefined foo"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			if tc.prevErr == "" {
				got = BuildRetryHandoffContext(wt, tc.attempt, tc.errCategory)
			} else {
				got = BuildRetryHandoffContextWithError(wt, tc.attempt, tc.errCategory, tc.prevErr)
			}
			for _, sub := range tc.wantSubstrs {
				if !strings.Contains(got, sub) {
					t.Errorf("expected %q in handoff:\n%s", sub, got)
				}
			}
			for _, sub := range tc.omitSubstrs {
				if strings.Contains(got, sub) {
					t.Errorf("did not expect %q in handoff:\n%s", sub, got)
				}
			}
		})
	}
}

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

func TestRunDAG_TableDriven(t *testing.T) {
	t.Run("multi-wave DAG succeeds and integrates all tasks", func(t *testing.T) {
		repo := initSchedulerTestGitRepo(t)
		planPath := filepath.Join(repo, "PLAN.json")
		p := &plan.Plan{
			Runner:     "stub",
			WaveChecks: []string{"true"},
			Tasks: []plan.Task{
				{ID: "T0", Title: "Already done", Wave: 0, Status: plan.StatusDone, WritableFiles: []string{"done.txt"}},
				{ID: "T1", Title: "Task 1", Wave: 1, Status: plan.StatusTodo, CommitMessage: "feat: task 1", WritableFiles: []string{"f1.txt"}, TargetedChecks: []string{"test -f f1.txt"}},
				{ID: "T2", Title: "Task 2", Wave: 2, DependsOn: []string{"T1"}, Status: plan.StatusTodo, CommitMessage: "feat: task 2", WritableFiles: []string{"f2.txt"}, TargetedChecks: []string{"test -f f2.txt"}},
			},
		}
		if err := plan.SavePlan(planPath, p); err != nil {
			t.Fatalf("SavePlan: %v", err)
		}
		reg := worker.NewRegistry()
		reg.Register(&stubWorkerAdapter{
			name: "stub",
			fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
				target := "f1.txt"
				if req.TaskID == "T2" {
					target = "f2.txt"
				}
				if err := os.WriteFile(filepath.Join(req.WorkDir, target), []byte(req.TaskID+"\n"), 0o644); err != nil {
					return worker.RunResult{}, err
				}
				return worker.RunResult{Usage: worker.UsageMetrics{Input: 20, Output: 10}}, nil
			},
		})
		tracker := ui.NewStatusTracker(filepath.Join(repo, ".agents", "status.json"), "main", []ui.TaskInit{
			{ID: "T0", Wave: 0, Status: plan.StatusDone},
			{ID: "T1", Wave: 1},
			{ID: "T2", Wave: 2},
		}, plan.MaxAttempts)
		cfg := RunConfig{
			PlanPath:    planPath,
			ReviewPath:  filepath.Join(repo, ".agents", "REVIEW.md"),
			Concurrency: 2,
			Runner:      "stub",
			Timeout:     10 * time.Second,
		}
		if err := RunDAG(context.Background(), repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, tracker, "run-dag", reg); err != nil {
			t.Fatalf("RunDAG failed: %v", err)
		}
		for _, f := range []string{"f1.txt", "f2.txt"} {
			if _, err := os.Stat(filepath.Join(repo, f)); err != nil {
				t.Fatalf("expected %s in repo: %v", f, err)
			}
		}
		if p.Tasks[1].Status != plan.StatusDone || p.Tasks[2].Status != plan.StatusDone {
			t.Fatalf("expected T1 and T2 DONE, got %s, %s", p.Tasks[1].Status, p.Tasks[2].Status)
		}
	})

	t.Run("worker failure propagates error from RunDAG", func(t *testing.T) {
		repo := initSchedulerTestGitRepo(t)
		planPath := filepath.Join(repo, "PLAN.json")
		p := &plan.Plan{
			Runner: "stub",
			Tasks: []plan.Task{
				{ID: "T1", Title: "Fail", Wave: 1, Status: plan.StatusTodo, WritableFiles: []string{"f1.txt"}, TargetedChecks: []string{"true"}},
			},
		}
		if err := plan.SavePlan(planPath, p); err != nil {
			t.Fatalf("SavePlan: %v", err)
		}
		reg := worker.NewRegistry()
		reg.Register(&stubWorkerAdapter{
			name: "stub",
			fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
				return worker.RunResult{RawOutput: "401 Unauthorized"}, errors.New("exit status 1")
			},
		})
		cfg := RunConfig{
			PlanPath:    planPath,
			ReviewPath:  filepath.Join(repo, ".agents", "REVIEW.md"),
			Concurrency: 1,
			Runner:      "stub",
			Timeout:     10 * time.Second,
		}
		err := RunDAG(context.Background(), repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, nil, "run-fail", reg)
		if err == nil {
			t.Fatal("expected RunDAG to fail when worker fails")
		}
	})

	t.Run("wave_checks failure propagates error from RunDAG", func(t *testing.T) {
		repo := initSchedulerTestGitRepo(t)
		planPath := filepath.Join(repo, "PLAN.json")
		p := &plan.Plan{
			Runner:     "stub",
			WaveChecks: []string{"false"},
			Tasks: []plan.Task{
				{ID: "T1", Title: "Task 1", Wave: 1, Status: plan.StatusTodo, CommitMessage: "feat: task 1", WritableFiles: []string{"f1.go"}, TargetedChecks: []string{"test -f f1.go"}},
			},
		}
		if err := plan.SavePlan(planPath, p); err != nil {
			t.Fatalf("SavePlan: %v", err)
		}
		reg := worker.NewRegistry()
		reg.Register(&stubWorkerAdapter{
			name: "stub",
			fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
				if err := os.WriteFile(filepath.Join(req.WorkDir, "f1.go"), []byte("package main\n"), 0o644); err != nil {
					return worker.RunResult{}, err
				}
				return worker.RunResult{}, nil
			},
		})
		cfg := RunConfig{
			PlanPath:    planPath,
			ReviewPath:  filepath.Join(repo, ".agents", "REVIEW.md"),
			Concurrency: 1,
			Runner:      "stub",
			Timeout:     10 * time.Second,
		}
		err := RunDAG(context.Background(), repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, nil, "run-wavefail", reg)
		if err == nil {
			t.Fatal("expected RunDAG to fail when wave_checks fail")
		}
	})
}

func TestRunDAGPerTaskTimeoutOverride(t *testing.T) {
	tests := []struct {
		name        string
		taskTimeout string
		cfgTimeout  time.Duration
		wantTimeout time.Duration
		wantErr     bool
	}{
		{
			name:        "per-task timeout overrides cfg timeout",
			taskTimeout: "250ms",
			cfgTimeout:  10 * time.Second,
			wantTimeout: 250 * time.Millisecond,
		},
		{
			name:        "empty task timeout falls back to cfg timeout",
			taskTimeout: "",
			cfgTimeout:  10 * time.Second,
			wantTimeout: 10 * time.Second,
		},
		{
			name:        "invalid task timeout fails",
			taskTimeout: "not-a-duration",
			cfgTimeout:  10 * time.Second,
			wantErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := initSchedulerTestGitRepo(t)
			planPath := filepath.Join(repo, "PLAN.json")
			p := &plan.Plan{
				Runner: "stub",
				Tasks: []plan.Task{
					{
						ID:             "T1",
						Title:          "Task 1",
						Wave:           1,
						Status:         plan.StatusTodo,
						Timeout:        tc.taskTimeout,
						CommitMessage:  "feat: task 1",
						WritableFiles:  []string{"f1.go"},
						TargetedChecks: []string{"test -f f1.go"},
					},
				},
			}
			if err := plan.SavePlan(planPath, p); err != nil {
				t.Fatalf("SavePlan: %v", err)
			}

			var gotTimeout time.Duration
			reg := worker.NewRegistry()
			reg.Register(&stubWorkerAdapter{
				name: "stub",
				fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
					gotTimeout = req.Timeout
					if err := os.WriteFile(filepath.Join(req.WorkDir, "f1.go"), []byte("package main\n"), 0o644); err != nil {
						return worker.RunResult{}, err
					}
					return worker.RunResult{}, nil
				},
			})

			cfg := RunConfig{
				PlanPath:    planPath,
				ReviewPath:  filepath.Join(repo, ".agents", "REVIEW.md"),
				Concurrency: 1,
				Runner:      "stub",
				Timeout:     tc.cfgTimeout,
			}
			err := RunDAG(context.Background(), repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, nil, "run-timeout", reg)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected RunDAG error for invalid task timeout, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("RunDAG unexpected error: %v", err)
			}
			if gotTimeout != tc.wantTimeout {
				t.Fatalf("worker RunRequest.Timeout = %s, want %s", gotTimeout, tc.wantTimeout)
			}
		})
	}
}

func TestRunDAGWaveChecksFailFastPreventsNextWave(t *testing.T) {
	repo := initSchedulerTestGitRepo(t)
	planPath := filepath.Join(repo, "PLAN.json")
	p := &plan.Plan{
		Runner:     "stub",
		WaveChecks: []string{"false"},
		Tasks: []plan.Task{
			{ID: "T1", Title: "Stage 1 Task", Wave: 1, Status: plan.StatusTodo, CommitMessage: "feat: stage one", WritableFiles: []string{"w1.go"}, TargetedChecks: []string{"test -f w1.go"}},
			{ID: "T2", Title: "Stage 2 Task", Wave: 2, Status: plan.StatusTodo, DependsOn: []string{"T1"}, CommitMessage: "feat: stage two", WritableFiles: []string{"w2.go"}, TargetedChecks: []string{"test -f w2.go"}},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}

	var mu sync.Mutex
	var called []string
	reg := worker.NewRegistry()
	reg.Register(&stubWorkerAdapter{
		name: "stub",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			mu.Lock()
			called = append(called, req.TaskID)
			mu.Unlock()
			target := "w1.go"
			if req.TaskID == "T2" {
				target = "w2.go"
			}
			if err := os.WriteFile(filepath.Join(req.WorkDir, target), []byte("package main\n"), 0o644); err != nil {
				return worker.RunResult{}, err
			}
			return worker.RunResult{}, nil
		},
	})

	cfg := RunConfig{
		PlanPath:    planPath,
		ReviewPath:  filepath.Join(repo, ".agents", "REVIEW.md"),
		Concurrency: 2,
		Runner:      "stub",
		Timeout:     10 * time.Second,
	}
	err := RunDAG(context.Background(), repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, nil, "run-wave-failfast", reg)
	if err == nil {
		t.Fatal("expected RunDAG to fail when wave 1 wave_checks fails")
	}

	mu.Lock()
	defer mu.Unlock()
	for _, id := range called {
		if id == "T2" {
			t.Fatalf("expected wave 2 task T2 not to run after wave 1 wave_checks failed; called=%v", called)
		}
	}
	if len(called) != 1 || called[0] != "T1" {
		t.Fatalf("expected only T1 to run, got %v", called)
	}
}

func TestRunDAGIntegrateFailedDoesNotInfiniteLoop(t *testing.T) {
	repo := initSchedulerTestGitRepo(t)
	planPath := filepath.Join(repo, "PLAN.json")
	p := &plan.Plan{
		Runner: "stub",
		Tasks: []plan.Task{
			{
				ID:             "T1",
				Title:          "Empty commit message triggers integrate failure",
				Wave:           1,
				Status:         plan.StatusTodo,
				CommitMessage:  "",
				WritableFiles:  []string{"w1.go"},
				TargetedChecks: []string{"test -f w1.go"},
			},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}

	var calls int
	var mu sync.Mutex
	reg := worker.NewRegistry()
	reg.Register(&stubWorkerAdapter{
		name: "stub",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			if err := os.WriteFile(filepath.Join(req.WorkDir, "w1.go"), []byte("package main\n"), 0o644); err != nil {
				return worker.RunResult{}, err
			}
			return worker.RunResult{}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg := RunConfig{
		PlanPath:    planPath,
		ReviewPath:  filepath.Join(repo, ".agents", "REVIEW.md"),
		Concurrency: 1,
		Runner:      "stub",
		Timeout:     5 * time.Second,
	}
	err := RunDAG(ctx, repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, nil, "run-integrate-fail", reg)
	if err == nil {
		t.Fatal("expected RunDAG to fail on integration error")
	}
	if ctx.Err() != nil {
		t.Fatalf("RunDAG timed out (possible infinite loop): %v", ctx.Err())
	}
	if p.Tasks[0].Status != plan.StatusIntegrateFailed {
		t.Fatalf("expected task status %q, got %q", plan.StatusIntegrateFailed, p.Tasks[0].Status)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected worker to run once, got %d", calls)
	}
}

func TestRunDAGIntegrateFailedResumeWithExistingCommit(t *testing.T) {
	repo := initSchedulerTestGitRepo(t)

	// Create an unintegrated commit on wt/T1 and remove the worktree directory to verify
	// PrepareWorktree + executeTaskWithRetriesPhases preserve and resume wt/T1.
	wtDir := filepath.Join(repo, ".worktrees", "T1")
	mustGit := func(dir string, args ...string) {
		t.Helper()
		if err := vcs.GitRun(dir, args...); err != nil {
			t.Fatalf("git %v in %s failed: %v", args, dir, err)
		}
	}
	mustGit(repo, "worktree", "add", "-B", "wt/T1", wtDir, "HEAD")
	if err := os.WriteFile(filepath.Join(wtDir, "resumed.txt"), []byte("from wt/T1\n"), 0o644); err != nil {
		t.Fatalf("write resumed.txt: %v", err)
	}
	mustGit(wtDir, "add", "resumed.txt")
	mustGit(wtDir, "commit", "-m", "feat: unintegrated worktree commit")
	mustGit(repo, "worktree", "remove", wtDir)

	// Advance main on a disjoint file so MergeWorktreeWithResolver uses the cherry-pick path.
	if err := os.WriteFile(filepath.Join(repo, "main.txt"), []byte("main\n"), 0o644); err != nil {
		t.Fatalf("write main.txt: %v", err)
	}
	mustGit(repo, "add", "main.txt")
	mustGit(repo, "commit", "-m", "chore: advance main")

	planPath := filepath.Join(repo, "PLAN.json")
	p := &plan.Plan{
		Runner: "stub",
		Tasks: []plan.Task{
			{
				ID:             "T1",
				Title:          "Resume unintegrated commit",
				Wave:           1,
				Status:         plan.StatusIntegrateFailed,
				CommitMessage:  "feat: resume T1",
				WritableFiles:  []string{"resumed.txt"},
				TargetedChecks: []string{"test -f resumed.txt"},
			},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}

	var calls int
	var mu sync.Mutex
	reg := worker.NewRegistry()
	reg.Register(&stubWorkerAdapter{
		name: "stub",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return worker.RunResult{}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg := RunConfig{
		PlanPath:    planPath,
		ReviewPath:  filepath.Join(repo, ".agents", "REVIEW.md"),
		Concurrency: 1,
		Runner:      "stub",
		Timeout:     5 * time.Second,
	}
	if err := RunDAG(ctx, repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, nil, "run-resume-int-failed", reg); err != nil {
		t.Fatalf("RunDAG resume failed: %v", err)
	}
	if p.Tasks[0].Status != plan.StatusDone {
		t.Fatalf("expected task status %q, got %q", plan.StatusDone, p.Tasks[0].Status)
	}
	if p.Tasks[0].CommitHash == "" {
		t.Fatal("expected CommitHash to be populated after resume integration")
	}
	if _, err := os.Stat(filepath.Join(repo, "resumed.txt")); err != nil {
		t.Fatalf("expected resumed.txt to be integrated into repo: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("expected worker not to re-run when resuming unintegrated commit, got %d calls", calls)
	}
}

func TestResolveRunnerToolGuidance(t *testing.T) {
	reg := worker.NewRegistryWithSpecs(map[string]worker.RunnerSpec{
		"custom": {
			Binary:       "custom-cli",
			ToolGuidance: "  Use native custom tools.  ",
		},
	})
	cases := []struct {
		name         string
		runner       string
		wantContains string
		wantEmpty    bool
	}{
		{name: "pi built-in", runner: "pi", wantContains: "read, edit, write, grep, find, ls"},
		{name: "opencode default", runner: "opencode", wantEmpty: true},
		{name: "custom spec", runner: "custom", wantContains: "Use native custom tools."},
		{name: "unknown runner", runner: "does-not-exist", wantEmpty: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveRunnerToolGuidance(reg, tc.runner)
			if tc.wantEmpty && got != "" {
				t.Fatalf("expected empty guidance, got %q", got)
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Fatalf("resolveRunnerToolGuidance(%q) = %q, want substring %q", tc.runner, got, tc.wantContains)
			}
		})
	}
}

package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/worker"
)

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

func TestExecuteTaskWithRetriesAllowsAttemptsAtOrAboveMaxAttempts(t *testing.T) {
	newTask := func() plan.Task {
		return plan.Task{
			ID:                 "T1",
			Title:              "Retry without reset",
			Attempts:           4,
			WritableFiles:      []string{"a.txt"},
			Requirements:       []string{"r"},
			AcceptanceCriteria: []string{"a"},
			TargetedChecks:     []string{"test -f a.txt"},
		}
	}

	t.Run("retries cleanly and succeeds", func(t *testing.T) {
		repo := t.TempDir()
		wt := initSchedulerTestGitRepo(t)
		planPath := filepath.Join(repo, "PLAN.json")
		calls := 0
		reg := worker.NewRegistry()
		reg.Register(&stubWorkerAdapter{
			name: "primary",
			fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
				calls++
				if calls == 1 {
					return worker.RunResult{RawOutput: "compile failed: undefined foo"}, errors.New("exit status 1")
				}
				if err := os.WriteFile(filepath.Join(req.WorkDir, "a.txt"), []byte("ok\n"), 0o644); err != nil {
					return worker.RunResult{}, err
				}
				return worker.RunResult{RawOutput: "done"}, nil
			},
		})
		task := newTask()
		p := &plan.Plan{Model: "m1", Runner: "primary", Tasks: []plan.Task{task}}
		var mu sync.Mutex
		tracker := ui.NewStatusTracker(filepath.Join(repo, "status.json"), "feat/test", []ui.TaskInit{{ID: "T1"}}, plan.MaxAttempts)
		_, updated, _, err := ExecuteTaskWithRetries(context.Background(), repo, wt, p, task, RunConfig{Runner: "primary"}, "", &mu, planPath, 0, nil, tracker, reg)
		if err != nil {
			t.Fatalf("expected retry to succeed, got %v", err)
		}
		if calls != 2 || updated.Attempts != 6 {
			t.Fatalf("expected 2 calls and total attempts 6, got calls=%d attempts=%d", calls, updated.Attempts)
		}
	})

	t.Run("bounds per-run loop to MaxAttempts", func(t *testing.T) {
		repo := t.TempDir()
		wt := initSchedulerTestGitRepo(t)
		planPath := filepath.Join(repo, "PLAN.json")
		calls := 0
		reg := worker.NewRegistry()
		reg.Register(&stubWorkerAdapter{
			name: "primary",
			fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
				calls++
				return worker.RunResult{RawOutput: "compile failed: undefined foo"}, errors.New("exit status 1")
			},
		})
		task := newTask()
		p := &plan.Plan{Model: "m1", Runner: "primary", Tasks: []plan.Task{task}}
		var mu sync.Mutex
		tracker := ui.NewStatusTracker(filepath.Join(repo, "status.json"), "feat/test", []ui.TaskInit{{ID: "T1"}}, plan.MaxAttempts)
		_, updated, _, err := ExecuteTaskWithRetries(context.Background(), repo, wt, p, task, RunConfig{Runner: "primary"}, "", &mu, planPath, 0, nil, tracker, reg)
		if err == nil {
			t.Fatalf("expected failure after bounded retries")
		}
		if calls != plan.MaxAttempts || updated.Attempts != 4+plan.MaxAttempts {
			t.Fatalf("expected %d calls and %d total attempts, got calls=%d attempts=%d", plan.MaxAttempts, 4+plan.MaxAttempts, calls, updated.Attempts)
		}
	})
}

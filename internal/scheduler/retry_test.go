package scheduler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

func TestClassifyRetryFailure(t *testing.T) {
	cases := []struct {
		name, category, prevErr, want string
	}{
		{name: "loop_detected", category: "loop_detected", want: "corrupted"},
		{name: "timeout_with_no_progress", category: "timeout_with_no_progress", want: "corrupted"},
		{name: "scope_thrash", category: "scope_thrash", want: "corrupted"},
		{name: "corrupted via prevErr", category: "timeout", prevErr: "timeout_with_no_progress: no progress in 10m", want: "corrupted"},
		{name: "loop via prevErr", category: "", prevErr: "loop detected: same edit repeated", want: "corrupted"},
		{name: "compile", category: "compile", want: "surgical"},
		{name: "test", category: "test", want: "surgical"},
		{name: "semantic_missing_test", category: "semantic_missing_test", want: "surgical"},
		{name: "audit", category: "audit", want: "surgical"},
		{name: "unknown empty", category: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyRetryFailure(tc.category, tc.prevErr); got != tc.want {
				t.Fatalf("ClassifyRetryFailure(%q, %q) = %q, want %q", tc.category, tc.prevErr, got, tc.want)
			}
		})
	}
}

func TestBuildRetryHandoffContextSurgicalExtractsFileLineErrors(t *testing.T) {
	wt := initSchedulerTestGitRepo(t)
	prevErr := strings.Join([]string{
		"internal/foo.go:12:3: undefined: bar",
		"noise line without location",
		"pkg/baz_test.go:44: expected 1 got 2",
		"a.go:1: first",
		"b.go:2: second",
		"c.go:3: third",
		"d.go:4: fourth-overflow-should-be-cut",
	}, "\n")
	got := BuildRetryHandoffContextWithError(wt, 2, "compile", prevErr)
	for _, want := range []string{"internal/foo.go:12:3: undefined: bar", "pkg/baz_test.go:44: expected 1 got 2", "Structured Diagnostics"} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in handoff:\n%s", want, got)
		}
	}
	if strings.Contains(got, "fourth-overflow-should-be-cut") {
		// Previous Failure Summary includes raw text; the structured section is capped at 5.
		section := got[strings.Index(got, "Structured Diagnostics"):]
		if strings.Contains(section, "fourth-overflow-should-be-cut") {
			t.Fatalf("structured diagnostics exceeded cap:\n%s", section)
		}
	}
	if lines := ExtractStructuredErrorLines(prevErr, 5); len(lines) != 5 {
		t.Fatalf("ExtractStructuredErrorLines len = %d, want 5: %v", len(lines), lines)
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

func TestExecuteTaskWithRetriesStableBaselineAndSingleError(t *testing.T) {
	repo := t.TempDir()
	wt := initSchedulerTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("repo baseline\n"), 0o644); err != nil {
		t.Fatalf("write repo README: %v", err)
	}
	planPath := filepath.Join(repo, "PLAN.json")
	var prompts []string
	calls := 0
	reg := worker.NewRegistry()
	reg.Register(&stubWorkerAdapter{
		name: "primary",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			calls++
			prompts = append(prompts, req.Prompt)
			if calls == 1 {
				_ = os.WriteFile(filepath.Join(wt, "README.md"), []byte("worktree mutated\n"), 0o644)
				_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("repo root mutated\n"), 0o644)
				return worker.RunResult{RawOutput: "compile failed: unique_retry_err_token"}, errors.New("exit status 1")
			}
			if err := os.WriteFile(filepath.Join(req.WorkDir, "a.txt"), []byte("ok\n"), 0o644); err != nil {
				return worker.RunResult{}, err
			}
			return worker.RunResult{RawOutput: "done"}, nil
		},
	})
	task := plan.Task{
		ID:                 "T1",
		Title:              "Stable baseline",
		Wave:               1,
		WritableFiles:      []string{"a.txt", "README.md"},
		ContextFiles:       []string{"README.md"},
		Requirements:       []string{"keep baseline stable"},
		AcceptanceCriteria: []string{"a.txt exists"},
		TargetedChecks:     []string{"test -f a.txt"},
	}
	p := &plan.Plan{Model: "m1", Runner: "primary", Tasks: []plan.Task{task}}
	var mu sync.Mutex
	tracker := ui.NewStatusTracker(filepath.Join(repo, "status.json"), "feat/test", []ui.TaskInit{{ID: "T1"}}, plan.MaxAttempts)
	_, _, _, err := ExecuteTaskWithRetries(context.Background(), repo, wt, p, task, RunConfig{Runner: "primary"}, "", &mu, planPath, 0, nil, tracker, reg)
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if calls != 2 || len(prompts) != 2 {
		t.Fatalf("expected 2 attempts and prompts, got calls=%d prompts=%d", calls, len(prompts))
	}
	const marker = "\n## Requirements\n"
	i1 := strings.Index(prompts[0], marker)
	i2 := strings.Index(prompts[1], marker)
	if i1 <= 0 || i2 <= 0 {
		t.Fatalf("missing %q marker in prompts", marker)
	}
	if prompts[0][:i1] != prompts[1][:i2] {
		t.Fatalf("baseline prefix changed across retries:\nattempt1:\n%s\nattempt2:\n%s", prompts[0][:i1], prompts[1][:i2])
	}
	prefix := prompts[1][:i2]
	if !strings.Contains(prefix, "L1: init") {
		t.Fatalf("retry prompt lost original baseline context:\n%s", prefix)
	}
	for _, mutated := range []string{"worktree mutated", "repo root mutated"} {
		if strings.Contains(prefix, mutated) {
			t.Fatalf("retry prompt leaked mutated baseline %q into context prefix:\n%s", mutated, prefix)
		}
	}
	retryPrompt := prompts[1]
	if strings.Contains(retryPrompt, "## Previous Attempt Error") {
		t.Fatalf("retry prompt duplicated Previous Attempt Error:\n%s", retryPrompt)
	}
	if got := strings.Count(retryPrompt, "unique_retry_err_token"); got != 1 {
		t.Fatalf("error text count = %d, want 1:\n%s", got, retryPrompt)
	}
}

func TestExecuteTaskWithRetriesLogsDefaultModelWhenEmpty(t *testing.T) {
	repo := t.TempDir()
	wt := initSchedulerTestGitRepo(t)
	planPath := filepath.Join(repo, "PLAN.json")
	var gotModel string
	reg := worker.NewRegistry()
	reg.Register(&stubWorkerAdapter{
		name: "primary",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			gotModel = req.Model
			if err := os.WriteFile(filepath.Join(req.WorkDir, "a.txt"), []byte("ok\n"), 0o644); err != nil {
				return worker.RunResult{}, err
			}
			return worker.RunResult{RawOutput: "done"}, nil
		},
	})
	task := plan.Task{
		ID:                 "T1",
		Title:              "Default model log",
		Wave:               1,
		WritableFiles:      []string{"a.txt"},
		Requirements:       []string{"create a.txt"},
		AcceptanceCriteria: []string{"a.txt exists"},
		TargetedChecks:     []string{"test -f a.txt"},
	}
	p := &plan.Plan{Runner: "primary", Tasks: []plan.Task{task}}
	var mu sync.Mutex
	var logBuf bytes.Buffer
	tracker := ui.NewStatusTracker(filepath.Join(repo, "status.json"), "feat/test", []ui.TaskInit{{ID: "T1"}}, plan.MaxAttempts)
	_, _, _, err := ExecuteTaskWithRetries(context.Background(), repo, wt, p, task, RunConfig{Runner: "primary", LogWriter: &logBuf}, "", &mu, planPath, 0, nil, tracker, reg)
	if err != nil {
		t.Fatalf("expected task to succeed, got %v", err)
	}
	if gotModel != "" {
		t.Fatalf("expected empty req.Model when unconfigured, got %q", gotModel)
	}
	wantLog := fmt.Sprintf("[T1] attempt 1/%d (runner=primary, model=default, thinking=low)", plan.MaxAttempts)
	if !strings.Contains(logBuf.String(), wantLog) {
		t.Fatalf("expected log to contain %q, got:\n%s", wantLog, logBuf.String())
	}
}

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
)

type failWriter struct {
	err error
}

func (w failWriter) Write(_ []byte) (int, error) {
	return 0, w.err
}

func TestLintAndPlanOptimizeHumanAndJSON(t *testing.T) {
	dir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(origWD); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})
	planPath := filepath.Join(dir, "PLAN.json")
	p := &plan.Plan{
		FeatureBranch: "feat/cov",
		Model:         plan.DefaultModel,
		Tasks: []plan.Task{
			{
				ID:                 "T1",
				Wave:               1,
				Title:              "Task 1",
				Status:             plan.StatusTodo,
				CommitMessage:      "feat: task 1",
				WritableFiles:      []string{"a.go"},
				Requirements:       []string{"implement a"},
				AcceptanceCriteria: []string{"tests pass"},
				TargetedChecks:     []string{"go test ./..."},
			},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}

	t.Run("lint human output", func(t *testing.T) {
		var out bytes.Buffer
		cmd := NewRootCmd(context.Background())
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"lint", "--plan", planPath})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("lint failed: %v", err)
		}
	})

	t.Run("plan-optimize json and write", func(t *testing.T) {
		var out bytes.Buffer
		cmd := NewRootCmd(context.Background())
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"plan-optimize", "--plan", planPath, "--json", "--write"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("plan-optimize failed: %v", err)
		}
		if !strings.Contains(out.String(), "{") {
			t.Fatalf("expected json output, got %q", out.String())
		}
	})

	t.Run("plan-optimize human output", func(t *testing.T) {
		var out bytes.Buffer
		cmd := NewRootCmd(context.Background())
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"plan-optimize", "--plan", planPath})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("plan-optimize human failed: %v", err)
		}
	})
}

func TestResumeAndSubcommandErrors_TableDriven(t *testing.T) {
	t.Run("resume resets IN_PROGRESS tasks and runs dry-run", func(t *testing.T) {
		repo := initDoctorTestRepo(t, ".worktrees/\n")
		binDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(binDir, "pi"), []byte("#!/bin/sh\necho \"pi 1.0.0\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(repo); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		planPath := filepath.Join(repo, "PLAN.json")
		p := &plan.Plan{
			FeatureBranch: "feat/resume",
			Runner:        "pi",
			Model:         plan.DefaultModel,
			Tasks: []plan.Task{
				{
					ID:                 "T1",
					Wave:               1,
					Title:              "Interrupted task",
					Status:             plan.StatusInProgress,
					CommitMessage:      "feat: resume t1",
					WritableFiles:      []string{"a.go"},
					Requirements:       []string{"req"},
					AcceptanceCriteria: []string{"ac"},
					TargetedChecks:     []string{"go test ./..."},
				},
			},
		}
		if err := plan.SavePlan(planPath, p); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		cmd := NewRootCmd(context.Background())
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"resume", "--plan", planPath, "--dry-run"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("resume --dry-run failed: %v", err)
		}
		if !strings.Contains(out.String(), "[RESUME] reset 1 IN_PROGRESS task(s) to TODO") {
			t.Fatalf("expected resume reset message, got:\n%s", out.String())
		}
		reloaded, err := plan.LoadPlan(planPath)
		if err != nil {
			t.Fatal(err)
		}
		if reloaded.Tasks[0].Status != plan.StatusTodo {
			t.Fatalf("expected task status reset to %q, got %q", plan.StatusTodo, reloaded.Tasks[0].Status)
		}
	})

	t.Run("resume missing plan returns error", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		cmd := NewRootCmd(context.Background())
		cmd.SetOut(&out)
		cmd.SetErr(&errBuf)
		cmd.SetArgs([]string{"resume", "--plan", filepath.Join(t.TempDir(), "missing.json")})
		if err := cmd.Execute(); err == nil {
			t.Fatal("expected error for missing plan")
		}
	})

	t.Run("lint returns error when plan has overlapping writable_files in same wave", func(t *testing.T) {
		dir := t.TempDir()
		planPath := filepath.Join(dir, "PLAN.json")
		p := &plan.Plan{
			FeatureBranch: "feat/lint-err",
			Model:         plan.DefaultModel,
			Tasks: []plan.Task{
				{
					ID:                 "T1",
					Wave:               1,
					Title:              "Task 1",
					Status:             plan.StatusTodo,
					CommitMessage:      "feat: t1",
					WritableFiles:      []string{"shared.go"},
					Requirements:       []string{"r1"},
					AcceptanceCriteria: []string{"a1"},
					TargetedChecks:     []string{"go test ./..."},
				},
				{
					ID:                 "T2",
					Wave:               1,
					Title:              "Task 2",
					Status:             plan.StatusTodo,
					CommitMessage:      "feat: t2",
					WritableFiles:      []string{"shared.go"},
					Requirements:       []string{"r2"},
					AcceptanceCriteria: []string{"a2"},
					TargetedChecks:     []string{"go test ./..."},
				},
			},
		}
		if err := plan.SavePlan(planPath, p); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		cmd := NewRootCmd(context.Background())
		cmd.SetOut(&out)
		cmd.SetErr(&errBuf)
		cmd.SetArgs([]string{"lint", "--plan", planPath})
		if err := cmd.Execute(); err == nil {
			t.Fatal("expected lint error for overlapping writable_files")
		}
	})

	t.Run("doctor --all-runners json", func(t *testing.T) {
		repo := initDoctorTestRepo(t, ".worktrees/\n")
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(repo); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		var out, errBuf bytes.Buffer
		cmd := NewRootCmd(context.Background())
		cmd.SetOut(&out)
		cmd.SetErr(&errBuf)
		cmd.SetArgs([]string{"doctor", "--all-runners", "--json"})
		_ = cmd.Execute()
		if !strings.Contains(out.String(), `"runners"`) {
			t.Fatalf("expected runners JSON field, got:\n%s", out.String())
		}
	})
}

func TestMutatingSubcommandsAcquireOrchestratorLock(t *testing.T) {
	basePlan := func() *plan.Plan {
		return &plan.Plan{
			FeatureBranch: "feat/lock",
			Tasks: []plan.Task{{
				ID:                 "T1",
				Wave:               3,
				Title:              "Task one",
				Status:             plan.StatusBlocked,
				LastError:          "scope violation",
				CommitMessage:      "feat: task one",
				WritableFiles:      []string{"a.go"},
				Requirements:       []string{"req"},
				AcceptanceCriteria: []string{"ac"},
				TargetedChecks:     []string{"go test ./..."},
			}},
		}
	}

	type runner struct {
		name string
		run  func(t *testing.T, deps subcommandDeps, out io.Writer) error
	}
	runners := []runner{
		{
			name: "retry",
			run: func(t *testing.T, deps subcommandDeps, out io.Writer) error {
				t.Helper()
				return runRetryWithDeps(out, "PLAN.json", true, "T1", deps)
			},
		},
		{
			name: "approve-scope",
			run: func(t *testing.T, deps subcommandDeps, out io.Writer) error {
				t.Helper()
				return runApproveScopeWithDeps(out, "PLAN.json", "T1", "b.go", deps)
			},
		},
		{
			name: "plan-optimize-write",
			run: func(t *testing.T, deps subcommandDeps, out io.Writer) error {
				t.Helper()
				return runPlanOptimizeWithDeps(out, "PLAN.json", true, false, deps)
			},
		},
	}

	for _, r := range runners {
		t.Run(r.name+" fails when lock held", func(t *testing.T) {
			repo := t.TempDir()
			unlock, err := vcs.AcquireOrchestratorLock(repo)
			if err != nil {
				t.Fatalf("AcquireOrchestratorLock: %v", err)
			}
			defer unlock()

			var saved int
			deps := defaultSubcommandDeps()
			deps.getwd = func() (string, error) { return repo, nil }
			deps.loadPlan = func(string, string) (*plan.Plan, error) { return basePlan(), nil }
			deps.savePlan = func(string, *plan.Plan) error {
				saved++
				return nil
			}

			var out bytes.Buffer
			err = r.run(t, deps, &out)
			if r.name == "retry" || r.name == "approve-scope" {
				if err != nil {
					t.Fatalf("queued control while lock held: %v", err)
				}
				data, rerr := os.ReadFile(filepath.Join(repo, ".agents", "control.jsonl"))
				if rerr != nil || len(data) == 0 {
					t.Fatalf("control.jsonl missing: %v", rerr)
				}
			} else if err == nil {
				t.Fatal("expected error while orchestrator lock is held")
			} else if !strings.Contains(err.Error(), "orchestrator lock already held by another running takt process") {
				t.Fatalf("error = %v, want orchestrator lock message", err)
			}
			if saved != 0 {
				t.Fatalf("savePlan called %d times while lock held, want 0", saved)
			}
		})

		t.Run(r.name+" succeeds unlocked and releases lock", func(t *testing.T) {
			repo := t.TempDir()
			var saved int
			deps := defaultSubcommandDeps()
			deps.getwd = func() (string, error) { return repo, nil }
			deps.loadPlan = func(string, string) (*plan.Plan, error) { return basePlan(), nil }
			deps.savePlan = func(string, *plan.Plan) error {
				saved++
				return nil
			}

			var out bytes.Buffer
			if err := r.run(t, deps, &out); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if saved != 1 {
				t.Fatalf("savePlan called %d times, want 1", saved)
			}
			unlock, err := vcs.AcquireOrchestratorLock(repo)
			if err != nil {
				t.Fatalf("lock was not released: %v", err)
			}
			unlock()
		})
	}
}

func TestRunPlanOptimizeTableDriven(t *testing.T) {
	optimalPlan := func() *plan.Plan {
		return &plan.Plan{
			FeatureBranch: "feat/opt-optimal",
			Tasks: []plan.Task{{
				ID:                 "T1",
				Wave:               1,
				Title:              "Task one",
				Status:             plan.StatusTodo,
				CommitMessage:      "feat: task one",
				WritableFiles:      []string{"a.go"},
				Requirements:       []string{"req"},
				AcceptanceCriteria: []string{"ac"},
				TargetedChecks:     []string{"go test ./..."},
			}},
		}
	}
	modifiedPlan := func() *plan.Plan {
		p := optimalPlan()
		p.Tasks[0].Wave = 3
		return p
	}

	tests := []struct {
		name       string
		plan       *plan.Plan
		loadErr    error
		getwdErr   error
		saveErr    error
		writeOut   bool
		asJSON     bool
		failWriter bool
		wantErrSub string
		wantSaved  bool
		wantOutSub string
	}{
		{
			name:       "getwd error",
			plan:       optimalPlan(),
			getwdErr:   errors.New("getwd boom"),
			wantErrSub: "getwd: getwd boom",
		},
		{
			name:       "load plan error",
			plan:       optimalPlan(),
			loadErr:    errors.New("load boom"),
			wantErrSub: "load boom",
		},
		{
			name:       "optimize validation error",
			plan:       &plan.Plan{},
			wantErrSub: "missing required field: feature_branch",
		},
		{
			name:       "save error when writing optimized plan",
			plan:       modifiedPlan(),
			writeOut:   true,
			saveErr:    errors.New("save boom"),
			wantErrSub: "save boom",
			wantSaved:  true,
		},
		{
			name:       "write out modified plan prints wrote message",
			plan:       modifiedPlan(),
			writeOut:   true,
			wantSaved:  true,
			wantOutSub: "Wrote optimized plan to PLAN.json",
		},
		{
			name:       "modified plan without write prints dry run message",
			plan:       modifiedPlan(),
			wantOutSub: "Dry-run only; re-run with --write to persist changes.",
		},
		{
			name:       "already optimal plan prints ok",
			plan:       optimalPlan(),
			wantOutSub: "plan is already optimal",
		},
		{
			name:       "json output encodes optimization result",
			plan:       modifiedPlan(),
			asJSON:     true,
			wantOutSub: `"modified": true`,
		},
		{
			name:       "json encode error is returned",
			plan:       optimalPlan(),
			asJSON:     true,
			failWriter: true,
			wantErrSub: "write boom",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var saved int
			deps := defaultSubcommandDeps()
			deps.getwd = func() (string, error) {
				if tc.getwdErr != nil {
					return "", tc.getwdErr
				}
				return t.TempDir(), nil
			}
			deps.loadPlan = func(string, string) (*plan.Plan, error) {
				if tc.loadErr != nil {
					return nil, tc.loadErr
				}
				return tc.plan, nil
			}
			deps.savePlan = func(string, *plan.Plan) error {
				saved++
				return tc.saveErr
			}

			var buf bytes.Buffer
			var out io.Writer = &buf
			if tc.failWriter {
				out = failWriter{err: errors.New("write boom")}
			}

			err := runPlanOptimizeWithDeps(out, "PLAN.json", tc.writeOut, tc.asJSON, deps)
			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("error = %v, want substring %q", err, tc.wantErrSub)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if (saved > 0) != tc.wantSaved {
				t.Fatalf("saved=%d, wantSaved=%v", saved, tc.wantSaved)
			}
			if tc.wantOutSub != "" && !strings.Contains(buf.String(), tc.wantOutSub) {
				t.Fatalf("output %q does not contain %q", buf.String(), tc.wantOutSub)
			}
		})
	}
}

func TestInspectArchivedLogFallbackAndLines(t *testing.T) {
	repo := initDoctorTestRepo(t, ".worktrees/\n")
	agentsDir := filepath.Join(repo, ".agents")
	planPath := filepath.Join(agentsDir, "PLAN.json")
	p := &plan.Plan{
		FeatureBranch: "feat/inspect",
		Model:         plan.DefaultModel,
		Tasks: []plan.Task{{
			ID:                 "T1",
			Wave:               1,
			Title:              "Done task",
			Status:             plan.StatusDone,
			CommitMessage:      "feat: done task",
			WritableFiles:      []string{"a.go"},
			Requirements:       []string{"req"},
			AcceptanceCriteria: []string{"ac"},
			TargetedChecks:     []string{"go test ./..."},
		}},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}

	oldLog := filepath.Join(agentsDir, "runs", "20260101T000000Z", "logs", "T1.log")
	if err := os.MkdirAll(filepath.Dir(oldLog), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldLog, []byte("stale-archive-marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	latestDir := filepath.Join(agentsDir, "runs", "20260102T000000Z", "logs")
	if err := os.MkdirAll(latestDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var content strings.Builder
	for i := 1; i <= 25; i++ {
		content.WriteString("line-")
		content.WriteString(string(rune('0' + i/10)))
		content.WriteString(string(rune('0' + i%10)))
		content.WriteString("\n")
	}
	latestLog := filepath.Join(latestDir, "T1.log")
	if err := os.WriteFile(latestLog, []byte(content.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	deps := defaultSubcommandDeps()
	deps.getwd = func() (string, error) { return repo, nil }

	t.Run("default lines uses latest archived log", func(t *testing.T) {
		var out bytes.Buffer
		if err := runInspectWithDeps(&out, planPath, "T1", deps); err != nil {
			t.Fatalf("inspect failed: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "LogTail ("+latestLog+")") {
			t.Fatalf("expected latest archived log path %q, got:\n%s", latestLog, got)
		}
		if strings.Contains(got, "stale-archive-marker") {
			t.Fatalf("expected latest archive only, got stale marker:\n%s", got)
		}
		if !strings.Contains(got, "line-06") || !strings.Contains(got, "line-25") {
			t.Fatalf("expected lines 06..25 in default 20-line tail, got:\n%s", got)
		}
		if strings.Contains(got, "line-05") {
			t.Fatalf("expected line-05 trimmed by default 20-line tail, got:\n%s", got)
		}
	})

	t.Run("lines option limits tail", func(t *testing.T) {
		var out bytes.Buffer
		if err := runInspectWithOptions(&out, planPath, "T1", inspectOptions{lines: 3}, deps); err != nil {
			t.Fatalf("inspect failed: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "line-23") || !strings.Contains(got, "line-25") {
			t.Fatalf("expected lines 23..25, got:\n%s", got)
		}
		if strings.Contains(got, "line-22") {
			t.Fatalf("expected line-22 excluded by --lines 3, got:\n%s", got)
		}
	})

	t.Run("cli lines flag", func(t *testing.T) {
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(repo); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		var out bytes.Buffer
		cmd := newInspectCmd()
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"T1", "--plan", planPath, "--lines", "2"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("inspect CLI failed: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "line-24") || !strings.Contains(got, "line-25") {
			t.Fatalf("expected lines 24..25, got:\n%s", got)
		}
		if strings.Contains(got, "line-23") {
			t.Fatalf("expected line-23 excluded by --lines 2, got:\n%s", got)
		}
	})
}

func TestInspectDiffForCommitAndWorktree(t *testing.T) {
	repo := initDoctorTestRepo(t, ".worktrees/\n")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("commit-diff-marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := vcs.GitRun(repo, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if err := vcs.GitRun(repo, "commit", "-m", "feat: add marker"); err != nil {
		t.Fatal(err)
	}
	head, err := vcs.GitOutput(repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	commitHash := strings.TrimSpace(head)

	planPath := filepath.Join(repo, ".agents", "PLAN.json")
	p := &plan.Plan{
		FeatureBranch: "feat/inspect-diff",
		Model:         plan.DefaultModel,
		Tasks: []plan.Task{
			{
				ID:                 "T1",
				Wave:               1,
				Title:              "Done task",
				Status:             plan.StatusDone,
				CommitHash:         commitHash,
				CommitMessage:      "feat: done",
				WritableFiles:      []string{"a.go"},
				Requirements:       []string{"req"},
				AcceptanceCriteria: []string{"ac"},
				TargetedChecks:     []string{"go test ./..."},
			},
			{
				ID:                 "T2",
				Wave:               1,
				Title:              "Active task",
				Status:             plan.StatusInProgress,
				CommitMessage:      "feat: active",
				WritableFiles:      []string{"b.go"},
				Requirements:       []string{"req"},
				AcceptanceCriteria: []string{"ac"},
				TargetedChecks:     []string{"go test ./..."},
			},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}

	worktree := filepath.Join(repo, ".worktrees", "T2")
	if err := os.MkdirAll(filepath.Join(repo, ".worktrees"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := vcs.GitRun(repo, "worktree", "add", "-b", "wt/T2", worktree, "HEAD"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "README.md"), []byte("worktree-diff-marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	deps := defaultSubcommandDeps()
	deps.getwd = func() (string, error) { return repo, nil }

	t.Run("commit hash uses git show", func(t *testing.T) {
		var out bytes.Buffer
		if err := runInspectWithOptions(&out, planPath, "T1", inspectOptions{lines: 5, showDiff: true}, deps); err != nil {
			t.Fatalf("inspect diff failed: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "Diff (commit "+commitHash+")") {
			t.Fatalf("expected commit diff header, got:\n%s", got)
		}
		if !strings.Contains(got, "commit-diff-marker") {
			t.Fatalf("expected git show output with marker, got:\n%s", got)
		}
	})

	t.Run("active worktree uses git diff", func(t *testing.T) {
		var out bytes.Buffer
		if err := runInspectWithOptions(&out, planPath, "T2", inspectOptions{lines: 5, showDiff: true}, deps); err != nil {
			t.Fatalf("inspect diff failed: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "Diff (worktree "+worktree+")") {
			t.Fatalf("expected worktree diff header, got:\n%s", got)
		}
		if !strings.Contains(got, "worktree-diff-marker") {
			t.Fatalf("expected worktree diff output with marker, got:\n%s", got)
		}
	})

	t.Run("cli diff flag", func(t *testing.T) {
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(repo); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		var out bytes.Buffer
		cmd := newInspectCmd()
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"T1", "--plan", planPath, "--diff", "--lines", "1"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("inspect --diff CLI failed: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "commit-diff-marker") {
			t.Fatalf("expected cli diff output with marker, got:\n%s", got)
		}
	})
}

func TestInspectRawVsFormattedAndQueuedControl(t *testing.T) {
	repo := initDoctorTestRepo(t, ".worktrees/\n")
	agentsDir := filepath.Join(repo, ".agents")
	planPath := filepath.Join(agentsDir, "PLAN.json")
	if err := os.MkdirAll(filepath.Join(agentsDir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := &plan.Plan{FeatureBranch: "feat/inspect2", Model: plan.DefaultModel, Tasks: []plan.Task{{ID: "T1", Wave: 1, Title: "One", Status: plan.StatusBlocked, CommitMessage: "feat: one", WritableFiles: []string{"a.go"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"a"}, TargetedChecks: []string{"go test ./..."}}}}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}
	rawLine := `{"type":"tool_execution_start","toolName":"read","args":{"path":"a.go"}}`
	if err := os.WriteFile(filepath.Join(agentsDir, "logs", "T1.log"), []byte(rawLine+"\nplain\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deps := defaultSubcommandDeps()
	deps.getwd = func() (string, error) { return repo, nil }
	var out bytes.Buffer
	if err := runInspectWithOptions(&out, planPath, "T1", inspectOptions{lines: 5}, deps); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), `"toolName"`) || !strings.Contains(out.String(), "[tool] read") {
		t.Fatalf("formatted inspect: %s", out.String())
	}
	out.Reset()
	if err := runInspectWithOptions(&out, planPath, "T1", inspectOptions{lines: 5, raw: true}, deps); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"toolName":"read"`) {
		t.Fatalf("raw inspect: %s", out.String())
	}

	// queued control when lock held
	unlock, err := vcs.AcquireOrchestratorLock(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	out.Reset()
	deps2 := defaultSubcommandDeps()
	deps2.getwd = func() (string, error) { return repo, nil }
	if err := runApproveScopeWithDeps(&out, planPath, "T1", "b.go", deps2); err != nil {
		t.Fatalf("approve queued: %v", err)
	}
	if err := runRetryWithDeps(&out, planPath, false, "T1", deps2); err != nil {
		t.Fatalf("retry queued: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(repo, ".agents", "control.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "approve-scope") || !strings.Contains(string(data), `"action":"retry"`) {
		t.Fatalf("control.jsonl: %s", string(data))
	}
}

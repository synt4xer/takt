package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/scheduler"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".worktrees/\n.agents/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".gitignore", "README.md")
	runGit("commit", "-m", "chore: initial commit")
	return repo
}

func runTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if err := vcs.GitRun(dir, args...); err != nil {
		t.Fatalf("git %v failed: %v", args, err)
	}
}

func TestShouldRunFinalChecks(t *testing.T) {
	planAllDone := &plan.Plan{
		FinalChecks: []string{"go test ./..."},
		Tasks: []plan.Task{
			{ID: "T1", Status: plan.StatusDone},
			{ID: "T2", Status: plan.StatusDone},
		},
	}
	planPartial := &plan.Plan{
		FinalChecks: []string{"go test ./..."},
		Tasks: []plan.Task{
			{ID: "T1", Status: plan.StatusDone},
			{ID: "T2", Status: plan.StatusBlocked},
		},
	}
	planNoFinalChecks := &plan.Plan{
		Tasks: []plan.Task{
			{ID: "T1", Status: plan.StatusDone},
		},
	}

	tests := []struct {
		name string
		cfg  Config
		p    *plan.Plan
		want bool
	}{
		{
			name: "all tasks done runs final checks",
			cfg:  Config{},
			p:    planAllDone,
			want: true,
		},
		{
			name: "no final checks flag disables final checks",
			cfg:  Config{NoFinalChecks: true},
			p:    planAllDone,
			want: false,
		},
		{
			name: "skip final flag disables final checks",
			cfg:  Config{SkipFinal: true},
			p:    planAllDone,
			want: false,
		},
		{
			name: "partial completion skips final checks",
			cfg:  Config{},
			p:    planPartial,
			want: false,
		},
		{
			name: "empty final checks list skips final checks",
			cfg:  Config{},
			p:    planNoFinalChecks,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldRunFinalChecks(tc.cfg, tc.p); got != tc.want {
				t.Fatalf("shouldRunFinalChecks(%+v) = %v, want %v", tc.cfg, got, tc.want)
			}
		})
	}
}

func TestRunDryRunTableDriven(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T) (repo string, cfg Config, p *plan.Plan)
		wantErrSub []string
	}{
		{
			name: "aggregates schema branch dag task wave and final check errors",
			setup: func(t *testing.T) (string, Config, *plan.Plan) {
				t.Helper()
				repo := initTestGitRepo(t)
				p := &plan.Plan{
					FeatureBranch:  "bad branch",
					SharedContext:  []string{"missing_shared.go"},
					WorktreeCopies: []string{"missing/dist"},
					WaveChecks:     []string{"if true; then echo bad"},
					FinalChecks:    []string{"for"},
					Tasks: []plan.Task{
						{ID: "", Wave: 1, Title: "absent id", Status: plan.StatusTodo},
						{
							ID:             "T1",
							Wave:           1,
							Title:          "",
							Status:         plan.StatusTodo,
							CommitMessage:  "",
							WritableFiles:  []string{""},
							WorktreeCopies: []string{"missing/file"},
							Requirements:   []string{"Update README.md"},
							TargetedChecks: []string{"go test -run TestNothing ./...", "if true; then echo bad"},
							ContextFiles:   []string{"missing_ctx.go:1-2"},
							Thinking:       "extreme",
							Timeout:        "bad-timeout",
						},
						{
							ID:            "T2",
							Wave:          1,
							Title:         "Bad status",
							Status:        "BOGUS",
							CommitMessage: "feat: t2",
							WritableFiles: []string{"a.go"},
						},
					},
				}
				return repo, Config{PlanPath: filepath.Join(repo, "missing-plan.json")}, p
			},
			wantErrSub: []string{
				"schema:",
				"feature_branch",
				"shared_context",
				"worktree_copies path",
				"title must not be empty",
				"writable_files contains empty path",
				"invalid shell syntax",
				"dummy no-op -run pattern",
				"invalid thinking",
				"invalid timeout",
				"invalid status",
				"wave_checks",
				"final_checks",
			},
		},
		{
			name: "worktrees gitignore missing reports error",
			setup: func(t *testing.T) (string, Config, *plan.Plan) {
				t.Helper()
				repo := initTestGitRepo(t)
				if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".agents/\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				runTestGit(t, repo, "add", ".gitignore")
				runTestGit(t, repo, "commit", "-m", "chore: drop worktree ignore")
				p := &plan.Plan{
					FeatureBranch: "feat/no-ignore",
					Tasks: []plan.Task{{
						ID:            "T1",
						Wave:          1,
						Title:         "Task one",
						Status:        plan.StatusTodo,
						CommitMessage: "feat: task one",
						WritableFiles: []string{"a.go"},
					}},
				}
				return repo, Config{}, p
			},
			wantErrSub: []string{".worktrees/ is not ignored"},
		},
		{
			name: "missing task filter reports wave selection error",
			setup: func(t *testing.T) (string, Config, *plan.Plan) {
				t.Helper()
				repo := initTestGitRepo(t)
				p := &plan.Plan{
					FeatureBranch: "feat/missing-task",
					Tasks: []plan.Task{{
						ID:            "T1",
						Wave:          1,
						Title:         "Task one",
						Status:        plan.StatusTodo,
						CommitMessage: "feat: task one",
						WritableFiles: []string{"a.go"},
					}},
				}
				return repo, Config{TaskID: "NOPE"}, p
			},
			wantErrSub: []string{`task "NOPE" not found in plan`},
		},
		{
			name: "valid plan passes with warnings wave auto-skip and history hints",
			setup: func(t *testing.T) (string, Config, *plan.Plan) {
				t.Helper()
				repo := initTestGitRepo(t)
				historyPath := filepath.Join(repo, ".agents", "history.jsonl")
				if err := telemetry.AppendHistory(historyPath, telemetry.HistoryRecord{
					TaskID:          "T1",
					Status:          "DONE",
					DurationSec:     30,
					FailureCategory: "none",
					Model:           "m1",
					Thinking:        "low",
					Phases:          &telemetry.PhaseDurations{Worker: 10, Gate: 1},
				}); err != nil {
					t.Fatal(err)
				}
				if err := telemetry.AppendHistory(historyPath, telemetry.HistoryRecord{
					TaskID:          "T2",
					Status:          "DONE",
					DurationSec:     12,
					FailureCategory: "none",
					Model:           "m1",
					Thinking:        "low",
				}); err != nil {
					t.Fatal(err)
				}
				p := &plan.Plan{
					FeatureBranch: "feat/dry-ok",
					WaveChecks:    []string{"go test ./..."},
					FinalChecks:   []string{"go test ./..."},
					Tasks: []plan.Task{
						{
							ID:             "T1",
							Wave:           1,
							Title:          "Task one",
							Status:         plan.StatusTodo,
							CommitMessage:  "feat: task one",
							WritableFiles:  []string{"newdir/a.go"},
							Requirements:   []string{"Update README.md"},
							TargetedChecks: []string{"go test ./..."},
						},
						{
							ID:             "T2",
							Wave:           2,
							Title:          "Task two",
							Status:         plan.StatusTodo,
							CommitMessage:  "feat: task two",
							WritableFiles:  []string{"b.go"},
							TargetedChecks: []string{"go test ./..."},
						},
					},
				}
				return repo, Config{}, p
			},
		},
		{
			name: "task filter limits validation and history to target task",
			setup: func(t *testing.T) (string, Config, *plan.Plan) {
				t.Helper()
				repo := initTestGitRepo(t)
				historyPath := filepath.Join(repo, ".agents", "history.jsonl")
				if err := telemetry.AppendHistory(historyPath, telemetry.HistoryRecord{
					TaskID:          "T1",
					Status:          "DONE",
					DurationSec:     15,
					FailureCategory: "none",
				}); err != nil {
					t.Fatal(err)
				}
				p := &plan.Plan{
					FeatureBranch: "feat/filter-ok",
					Tasks: []plan.Task{
						{
							ID:            "T1",
							Wave:          1,
							Title:         "Task one",
							Status:        plan.StatusTodo,
							CommitMessage: "feat: task one",
							WritableFiles: []string{"a.go"},
						},
						{
							ID:            "T2",
							Wave:          1,
							Title:         "",
							Status:        "BOGUS",
							CommitMessage: "",
							WritableFiles: nil,
						},
					},
				}
				return repo, Config{TaskID: "T1"}, p
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo, cfg, p := tc.setup(t)
			err := runDryRun(repo, cfg, p)
			if len(tc.wantErrSub) == 0 {
				if err != nil {
					t.Fatalf("unexpected dry-run error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected dry-run error containing %v, got nil", tc.wantErrSub)
			}
			for _, sub := range tc.wantErrSub {
				if !strings.Contains(err.Error(), sub) {
					t.Fatalf("expected dry-run error to contain %q, got:\n%s", sub, err.Error())
				}
			}
		})
	}
}

func TestPreflightWithRegistryTableDriven(t *testing.T) {
	okTasks := []plan.Task{{
		ID:            "T1",
		Wave:          1,
		Title:         "Task one",
		Status:        plan.StatusTodo,
		CommitMessage: "feat: task one",
		WritableFiles: []string{"a.go"},
	}}

	tests := []struct {
		name       string
		buildDeps  func(t *testing.T, repo string) (string, Config, *plan.Plan, *worker.Registry)
		wantErrSub string
		verify     func(t *testing.T, p *plan.Plan)
	}{
		{
			name: "unknown runner adapter reports error",
			buildDeps: func(t *testing.T, repo string) (string, Config, *plan.Plan, *worker.Registry) {
				t.Helper()
				return repo, Config{}, &plan.Plan{FeatureBranch: "feat/pf-unknown", Tasks: []plan.Task{{
					ID:     "T1",
					Wave:   1,
					Runner: "ghost",
				}}}, worker.NewRegistry()
			},
			wantErrSub: "unknown worker adapter",
		},
		{
			name: "git status failure outside repository",
			buildDeps: func(t *testing.T, _ string) (string, Config, *plan.Plan, *worker.Registry) {
				t.Helper()
				return t.TempDir(), Config{SkipWorker: true}, &plan.Plan{FeatureBranch: "feat/pf-nogit"}, nil
			},
			wantErrSub: "git status",
		},
		{
			name: "dirty working tree reports files outside agents",
			buildDeps: func(t *testing.T, repo string) (string, Config, *plan.Plan, *worker.Registry) {
				t.Helper()
				repo = initTestGitRepo(t)
				if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return repo, Config{SkipWorker: true}, &plan.Plan{FeatureBranch: "feat/pf-dirty"}, nil
			},
			wantErrSub: "dirty files outside .agents/: dirty.txt",
		},
		{
			name: "missing worktrees gitignore reports error",
			buildDeps: func(t *testing.T, _ string) (string, Config, *plan.Plan, *worker.Registry) {
				t.Helper()
				repo := initTestGitRepo(t)
				if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".agents/\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				runTestGit(t, repo, "add", ".gitignore")
				runTestGit(t, repo, "commit", "-m", "chore: drop worktree ignore")
				return repo, Config{SkipWorker: true}, &plan.Plan{FeatureBranch: "feat/pf-no-ignore"}, nil
			},
			wantErrSub: ".worktrees/ is not ignored",
		},
		{
			name: "invalid feature branch name reports error",
			buildDeps: func(t *testing.T, repo string) (string, Config, *plan.Plan, *worker.Registry) {
				t.Helper()
				return repo, Config{SkipWorker: true}, &plan.Plan{FeatureBranch: "bad branch"}, nil
			},
			wantErrSub: "invalid feature_branch",
		},
		{
			name: "creates feature branch from main and resolves base commit",
			buildDeps: func(t *testing.T, repo string) (string, Config, *plan.Plan, *worker.Registry) {
				t.Helper()
				return repo, Config{SkipWorker: true}, &plan.Plan{FeatureBranch: "feat/pf-create", Tasks: okTasks}, nil
			},
			verify: func(t *testing.T, p *plan.Plan) {
				t.Helper()
				if strings.TrimSpace(p.BaseCommit) == "" {
					t.Fatalf("expected BaseCommit to be resolved")
				}
			},
		},
		{
			name: "validates task filtered runner escalation and fallback binaries",
			buildDeps: func(t *testing.T, repo string) (string, Config, *plan.Plan, *worker.Registry) {
				t.Helper()
				runTestGit(t, repo, "checkout", "-b", "feat/pf-runners")
				binDir := t.TempDir()
				for _, bin := range []string{"r1bin", "r2bin", "r3bin"} {
					if err := os.WriteFile(filepath.Join(binDir, bin), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				reg := worker.NewRegistryWithSpecs(map[string]worker.RunnerSpec{
					"r1": {Binary: "r1bin"},
					"r2": {Binary: "r2bin"},
					"r3": {Binary: "r3bin"},
				})
				p := &plan.Plan{
					FeatureBranch: "feat/pf-runners",
					BaseCommit:    "abc123",
					Runner:        "r1",
					Tasks: []plan.Task{
						{
							ID:              "T1",
							Wave:            1,
							Title:           "Task one",
							Status:          plan.StatusTodo,
							FallbackRunner:  "r2",
							EscalationChain: []plan.EscalationTarget{{Runner: "r3"}},
						},
						{
							ID:     "T2",
							Wave:   1,
							Runner: "ghost",
						},
					},
				}
				return repo, Config{TaskID: "T1", Runner: "r1"}, p, reg
			},
		},
		{
			name: "validates plan fallback escalation auditor and duplicate runners",
			buildDeps: func(t *testing.T, repo string) (string, Config, *plan.Plan, *worker.Registry) {
				t.Helper()
				runTestGit(t, repo, "checkout", "-b", "feat/pf-fallbacks")
				binDir := t.TempDir()
				for _, bin := range []string{"r1bin", "r2bin", "r4bin", "r5bin"} {
					if err := os.WriteFile(filepath.Join(binDir, bin), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				reg := worker.NewRegistryWithSpecs(map[string]worker.RunnerSpec{
					"r1": {Binary: "r1bin"},
					"r2": {Binary: "r2bin"},
					"r4": {Binary: "r4bin"},
					"r5": {Binary: "r5bin"},
				})
				p := &plan.Plan{
					FeatureBranch:   "feat/pf-fallbacks",
					BaseCommit:      "abc123",
					Runner:          "r1",
					FallbackRunner:  "r4",
					EscalationChain: []plan.EscalationTarget{{Runner: "r5"}},
					AuditorModel:    "audit-model",
					AuditorRunner:   "r2",
					Tasks: []plan.Task{
						{
							ID:             "TD",
							Wave:           1,
							Status:         plan.StatusDone,
							FallbackRunner: "ghost-done",
						},
						{
							ID:             "TB",
							Wave:           1,
							Status:         plan.StatusBlocked,
							FallbackRunner: "ghost-blocked",
						},
						{
							ID:             "T1",
							Wave:           1,
							Title:          "Task one",
							Status:         plan.StatusTodo,
							FallbackRunner: "   ",
						},
						{
							ID:             "T2",
							Wave:           1,
							Title:          "Task two",
							Status:         plan.StatusTodo,
							Runner:         "R1",
							FallbackRunner: "r2",
						},
					},
				}
				return repo, Config{Runner: "r1"}, p, reg
			},
		},
		{
			name: "falls back to default runner when plan has no tasks",
			buildDeps: func(t *testing.T, repo string) (string, Config, *plan.Plan, *worker.Registry) {
				t.Helper()
				runTestGit(t, repo, "checkout", "-b", "feat/pf-empty")
				binDir := t.TempDir()
				if err := os.WriteFile(filepath.Join(binDir, "r1bin"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				reg := worker.NewRegistryWithSpecs(map[string]worker.RunnerSpec{
					"r1": {Binary: "r1bin"},
				})
				return repo, Config{Runner: "r1"}, &plan.Plan{FeatureBranch: "feat/pf-empty"}, reg
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := initTestGitRepo(t)
			var cfg Config
			var p *plan.Plan
			var reg *worker.Registry
			gotRepo, gotCfg, gotP, gotReg := tc.buildDeps(t, repo)
			repo, cfg, p, reg = gotRepo, gotCfg, gotP, gotReg
			err := preflightWithRegistry(repo, cfg, p, reg)
			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("error = %v, want substring %q", err, tc.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected preflight error: %v", err)
			}
			if tc.verify != nil {
				tc.verify(t, p)
			}
		})
	}
}

func TestRunDryRun(t *testing.T) {
	tmp := t.TempDir()
	initGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = tmp
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	initGit("init")
	if err := os.WriteFile(filepath.Join(tmp, ".gitignore"), []byte(".worktrees/\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "ctx.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write ctx.go: %v", err)
	}

	validPlan := &plan.Plan{
		FeatureBranch: "feat/dry-run-ok",
		SharedContext: []string{"ctx.go:1-2"},
		Tasks: []plan.Task{
			{
				ID:            "T1",
				Wave:          1,
				Title:         "Add handler",
				Status:        plan.StatusTodo,
				CommitMessage: "feat(api): add handler",
				WritableFiles: []string{"a.go"},
				ContextFiles:  []string{"ctx.go:1-2"},
			},
			{
				ID:            "T2",
				Wave:          1,
				Title:         "Add test",
				Status:        plan.StatusTodo,
				CommitMessage: "test(api): add handler test",
				WritableFiles: []string{"a_test.go"},
			},
		},
	}
	if err := runDryRun(tmp, Config{}, validPlan); err != nil {
		t.Fatalf("expected valid dry-run to pass, got: %v", err)
	}

	badPlan := &plan.Plan{
		FeatureBranch: "bad branch",
		Tasks: []plan.Task{
			{
				ID:            "T1",
				Wave:          1,
				Title:         "First",
				Status:        plan.StatusTodo,
				CommitMessage: "feat: step one",
				WritableFiles: []string{"shared.go"},
				ContextFiles:  []string{"missing.go:1-5"},
			},
			{
				ID:            "T2",
				Wave:          1,
				Title:         "Second",
				Status:        plan.StatusTodo,
				CommitMessage: "feat: second",
				WritableFiles: []string{"shared.go"},
			},
		},
	}
	err := runDryRun(tmp, Config{}, badPlan)
	if err == nil {
		t.Fatalf("expected dry-run failure for invalid plan")
	}
	msg := err.Error()
	for _, substr := range []string{"feature_branch", "writable_files overlap", "missing.go"} {
		if !strings.Contains(msg, substr) {
			t.Fatalf("expected dry-run error to contain %q, got:\n%s", substr, msg)
		}
	}
}

func TestPruneStaleWorktrees(t *testing.T) {
	tmp := initTestGitRepo(t)
	runTestGit(t, tmp, "worktree", "add", "-b", "wt/T1", filepath.Join(tmp, ".worktrees", "T1"))
	runTestGit(t, tmp, "worktree", "add", "-b", "wt/T2", filepath.Join(tmp, ".worktrees", "T2"))
	if err := os.MkdirAll(filepath.Join(tmp, ".worktrees", "ORPHAN"), 0o755); err != nil {
		t.Fatal(err)
	}

	logsDir := filepath.Join(tmp, ".agents", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orphanLog := filepath.Join(logsDir, "ORPHAN.log")
	t2Log := filepath.Join(logsDir, "T2.log")
	_ = os.WriteFile(orphanLog, []byte("stale"), 0o644)
	_ = os.WriteFile(t2Log, []byte("keep"), 0o644)

	planPath := filepath.Join(tmp, ".agents", "PLAN.json")
	p := &plan.Plan{
		FeatureBranch: "feat/prune-check",
		Tasks: []plan.Task{
			{ID: "T1", Wave: 1, Title: "Done task", Status: plan.StatusDone, CommitMessage: "feat: t1", WritableFiles: []string{"a.go"}},
			{ID: "T2", Wave: 1, Title: "Active task", Status: plan.StatusTodo, CommitMessage: "feat: t2", WritableFiles: []string{"b.go"}},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}

	if err := pruneStale(tmp, planPath); err != nil {
		t.Fatalf("pruneStale failed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(tmp, ".worktrees", "T1")); !os.IsNotExist(err) {
		t.Fatalf("expected DONE worktree T1 to be removed")
	}
	if _, err := os.Stat(filepath.Join(tmp, ".worktrees", "ORPHAN")); !os.IsNotExist(err) {
		t.Fatalf("expected orphan worktree ORPHAN to be removed")
	}
	if _, err := os.Stat(filepath.Join(tmp, ".worktrees", "T2")); err != nil {
		t.Fatalf("expected active worktree T2 to remain, got err: %v", err)
	}
	if _, err := os.Stat(orphanLog); !os.IsNotExist(err) {
		t.Fatalf("expected ORPHAN.log to be pruned")
	}
	if _, err := os.Stat(t2Log); err != nil {
		t.Fatalf("expected active T2.log to remain, got err: %v", err)
	}
}

func TestRunDryRunEnhancedChecks(t *testing.T) {
	tmp := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = tmp
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(tmp, ".gitignore"), []byte(".worktrees/\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	badSyntaxPlan := &plan.Plan{
		FeatureBranch: "feat/syntax-check",
		Tasks: []plan.Task{
			{
				ID:             "T1",
				Wave:           1,
				Title:          "Check syntax",
				Status:         plan.StatusTodo,
				CommitMessage:  "feat(api): check syntax",
				WritableFiles:  []string{"missingdir/newfile.go"},
				TargetedChecks: []string{"if true; then echo oops"},
			},
		},
	}
	err := runDryRun(tmp, Config{}, badSyntaxPlan)
	if err == nil {
		t.Fatalf("expected dry-run failure for invalid targeted_checks shell syntax")
	}
	if !strings.Contains(err.Error(), "syntax error") && !strings.Contains(err.Error(), "invalid shell syntax") {
		t.Fatalf("expected syntax error in dry-run output, got: %v", err)
	}

	badSyntaxPlan.Tasks[0].TargetedChecks = []string{"go vet ./..."}
	if err := runDryRun(tmp, Config{}, badSyntaxPlan); err != nil {
		t.Fatalf("expected valid dry-run with missing parent dir to pass with warning, got: %v", err)
	}
}

func TestProbePreflightWarningsCrossStackAndGoEmbed(t *testing.T) {
	t.Run("non-go repo ignores go:embed", func(t *testing.T) {
		repo := initTestGitRepo(t)
		hooksDir := filepath.Join(repo, ".githooks")
		if err := os.MkdirAll(hooksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hooksDir, "pre-commit"), []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		p := &plan.Plan{WorktreeCopies: []string{"dist/bundle.js"}}
		warnings := probePreflightWarnings(repo, p, "")
		joined := strings.Join(warnings, "\n")
		if !strings.Contains(joined, ".githooks/pre-commit exists but is not executable") {
			t.Fatalf("expected pre-commit executable warning, got:\n%s", joined)
		}
		if !strings.Contains(joined, `worktree_copies "dist/bundle.js" does not exist`) {
			t.Fatalf("expected missing worktree_copies warning, got:\n%s", joined)
		}
		if strings.Contains(joined, "//go:embed") {
			t.Fatalf("did not expect go:embed warning without go.mod, got:\n%s", joined)
		}
	})

	t.Run("go repo warns on gitignored go:embed asset missing from worktree_copies", func(t *testing.T) {
		repo := initTestGitRepo(t)
		if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".worktrees/\n.agents/\nweb/static/app.css\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/app\n\ngo 1.24\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(repo, "web", "static"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "web", "static", "app.css"), []byte("body{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "web", "embed.go"), []byte("package web\n\nimport _ \"embed\"\n\n//go:embed static/*\nvar StaticFS any\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		warnings := probePreflightWarnings(repo, &plan.Plan{}, "")
		joined := strings.Join(warnings, "\n")
		if !strings.Contains(joined, "//go:embed") || !strings.Contains(joined, "web/static/app.css") {
			t.Fatalf("expected go:embed warning for web/static/app.css, got:\n%s", joined)
		}

		warningsCovered := probePreflightWarnings(repo, &plan.Plan{WorktreeCopies: []string{"web/static"}}, "")
		if strings.Contains(strings.Join(warningsCovered, "\n"), "//go:embed") {
			t.Fatalf("did not expect go:embed warning once covered by worktree_copies, got:\n%v", warningsCovered)
		}
	})
}

func TestPreflightBranchGuardAndOrchestratorLock(t *testing.T) {
	repo := initTestGitRepo(t)
	if err := vcs.GitRun(repo, "checkout", "-b", "feat/other"); err != nil {
		t.Fatal(err)
	}

	p := &plan.Plan{FeatureBranch: "feat/expected"}
	err := preflight(repo, Config{SkipWorker: true}, p)
	if err == nil || !strings.Contains(err.Error(), `current branch is "feat/other", expected "feat/expected"`) {
		t.Fatalf("expected branch guard error, got: %v", err)
	}

	if err := vcs.GitRun(repo, "branch", "feat/expected", "main"); err != nil {
		t.Fatal(err)
	}
	if err := preflight(repo, Config{SkipWorker: true}, p); err != nil {
		t.Fatalf("preflight checkout existing feature branch failed: %v", err)
	}
	cur, _ := vcs.GitOutput(repo, "rev-parse", "--abbrev-ref", "HEAD")
	if strings.TrimSpace(cur) != "feat/expected" {
		t.Fatalf("expected branch feat/expected, got %q", cur)
	}

	unlock1, err := vcs.AcquireOrchestratorLock(repo)
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	if _, err := vcs.AcquireOrchestratorLock(repo); err == nil {
		unlock1()
		t.Fatalf("expected second lock acquisition to fail while first is held")
	}
	unlock1()
	unlock2, err := vcs.AcquireOrchestratorLock(repo)
	if err != nil {
		t.Fatalf("re-acquire after unlock failed: %v", err)
	}
	unlock2()
}

func TestIntegrateWorktreeHookFailureRollbackAndRetryRecovery(t *testing.T) {
	repo := initTestGitRepo(t)
	if err := vcs.GitRun(repo, "checkout", "-b", "feat/hook-rollback"); err != nil {
		t.Fatal(err)
	}

	hookPath := filepath.Join(repo, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	task := plan.Task{
		ID:             "T1",
		Wave:           1,
		Status:         plan.StatusGatePassed,
		CommitMessage:  "feat: add app file",
		WritableFiles:  []string{"app.txt"},
		TargetedChecks: []string{"test -f app.txt"},
	}
	wtDir, err := vcs.PrepareWorktree(repo, vcs.WorktreeOptions{TaskID: task.ID, TaskStatus: task.Status})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "app.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, intErr := vcs.IntegrateWorktree(repo, wtDir, task.ID, task.CommitMessage, []string{"app.txt"}, nil)
	if intErr == nil {
		t.Fatalf("expected IntegrateWorktree to fail on pre-commit hook")
	}

	porcelain, err := vcs.GitOutput(wtDir, "status", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(porcelain, "?? app.txt") {
		t.Fatalf("expected unstaged '?? app.txt' after rollback, got %q", porcelain)
	}

	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	task.Status = plan.StatusIntegrateFailed
	p := &plan.Plan{FeatureBranch: "feat/hook-rollback", Tasks: []plan.Task{task}}
	var mu sync.Mutex
	changed, _, _, execErr := scheduler.ExecuteTaskWithRetries(context.Background(), repo, wtDir, p, task, scheduler.RunConfig{}, "", &mu, filepath.Join(repo, ".agents", "PLAN.json"), 0, nil, nil, defaultWorkerRegistry)
	if execErr != nil {
		t.Fatalf("resume ExecuteTaskWithRetries failed: %v", execErr)
	}
	hash, err := vcs.IntegrateWorktree(repo, wtDir, task.ID, task.CommitMessage, changed, nil)
	if err != nil || hash == "" {
		t.Fatalf("recovery IntegrateWorktree failed: hash=%q err=%v", hash, err)
	}
}

func TestDryRun20DAGOverlapWorktreeCopiesAndRequirements(t *testing.T) {
	tmp := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(tmp, ".gitignore"), []byte(".worktrees/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "a.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "ref.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, tmp, "add", ".gitignore", "a.go", "ref.go")
	runTestGit(t, tmp, "commit", "-m", "base")

	overlapPlan := &plan.Plan{
		FeatureBranch: "feat/dag-overlap",
		Tasks: []plan.Task{
			{ID: "A", Wave: 1, Title: "root", Status: plan.StatusTodo, CommitMessage: "feat: a", WritableFiles: []string{"root.go"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"ac"}, TargetedChecks: []string{"npm test"}},
			{ID: "B", Wave: 2, DependsOn: []string{"A"}, Title: "b", Status: plan.StatusTodo, CommitMessage: "feat: b", WritableFiles: []string{"a.go"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"ac"}, TargetedChecks: []string{"npm test"}},
			{ID: "C", Wave: 2, DependsOn: []string{"A"}, Title: "c", Status: plan.StatusTodo, CommitMessage: "feat: c", WritableFiles: []string{"a.go"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"ac"}, TargetedChecks: []string{"npm test"}},
		},
	}
	if err := runDryRun(tmp, Config{}, overlapPlan); err == nil || !strings.Contains(err.Error(), "writable_files overlap") {
		t.Fatalf("expected sibling DAG overlap error, got %v", err)
	}

	badChecksPlan := &plan.Plan{
		FeatureBranch:  "feat/dag-chain",
		WorktreeCopies: []string{"missing/dist"},
		Tasks: []plan.Task{
			{ID: "A", Wave: 1, Title: "a", Status: plan.StatusTodo, CommitMessage: "feat: a", WritableFiles: []string{"a.go"}, Requirements: []string{"Update ref.go helper"}, AcceptanceCriteria: []string{"ac"}, TargetedChecks: []string{"go test -run TestNothing ./..."}},
			{ID: "B", Wave: 2, DependsOn: []string{"A"}, Title: "b", Status: plan.StatusTodo, CommitMessage: "feat: b", WritableFiles: []string{"a.go"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"ac"}, TargetedChecks: []string{"npm test"}},
		},
	}
	err := runDryRun(tmp, Config{}, badChecksPlan)
	if err == nil || !strings.Contains(err.Error(), "dummy no-op -run pattern") || !strings.Contains(err.Error(), "worktree_copies path") {
		t.Fatalf("expected dummy -run and missing worktree_copies errors, got %v", err)
	}

	warnings := plan.CheckRequirementsReferences(tmp, badChecksPlan.Tasks[0], nil)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "ref.go") {
		t.Fatalf("expected warning for ref.go, got %v", warnings)
	}
}

func TestControlPlaneSubcommands(t *testing.T) {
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
	planPath := filepath.Join(dir, ".agents", "PLAN.json")
	if err := os.MkdirAll(filepath.Join(dir, ".agents", "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := &plan.Plan{
		FeatureBranch: "feat/control-plane",
		BaseCommit:    "abc123",
		Model:         plan.DefaultModel,
		Tasks: []plan.Task{
			{
				ID:            "t1",
				Wave:          1,
				Title:         "Blocked task",
				Status:        plan.StatusBlocked,
				Attempts:      2,
				Thinking:      "medium",
				CommitMessage: "feat: task 1",
				WritableFiles: []string{"a.go"},
				LastError:     "NEED_FILE: b.go",
				CommitHash:    "deadbeef",
			},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agents", "logs", "t1.log"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Execute(context.Background(), []string{"approve-scope", "--plan", planPath, "t1", "./b.go"}); err != nil {
		t.Fatalf("approve-scope failed: %v", err)
	}
	if err := Execute(context.Background(), []string{"approve-scope", "--plan", planPath, "t1", "b.go"}); err != nil {
		t.Fatalf("approve-scope duplicate failed: %v", err)
	}
	loaded, err := plan.LoadPlanForRepo(dir, planPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Tasks[0].Status != plan.StatusTodo || loaded.Tasks[0].LastError != "" {
		t.Fatalf("expected TODO with cleared LastError, got status=%s err=%q", loaded.Tasks[0].Status, loaded.Tasks[0].LastError)
	}
	if len(loaded.Tasks[0].WritableFiles) != 2 || loaded.Tasks[0].WritableFiles[1] != "b.go" {
		t.Fatalf("expected deduplicated [a.go b.go], got %v", loaded.Tasks[0].WritableFiles)
	}

	loaded.Tasks[0].Status = plan.StatusBlocked
	loaded.Tasks[0].LastError = "failed"
	if err := plan.SavePlan(planPath, loaded); err != nil {
		t.Fatal(err)
	}
	if err := Execute(context.Background(), []string{"retry", "--plan", planPath, "--reset", "t1"}); err != nil {
		t.Fatalf("retry --reset failed: %v", err)
	}
	loaded2, err := plan.LoadPlanForRepo(dir, planPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded2.Tasks[0].Status != plan.StatusTodo || loaded2.Tasks[0].Attempts != 0 || loaded2.Tasks[0].CommitHash != "" {
		t.Fatalf("expected reset task, got %+v", loaded2.Tasks[0])
	}

	if err := Execute(context.Background(), []string{"inspect", "--plan", planPath, "t1"}); err != nil {
		t.Fatalf("inspect failed: %v", err)
	}
}

func TestE2EMockPiOrchestration(t *testing.T) {
	repo := initTestGitRepo(t)

	baseHeadOut, err := vcs.GitOutput(repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	baseHead := strings.TrimSpace(baseHeadOut)
	runTestGit(t, repo, "checkout", "-b", "feat/e2e-mock")

	mockBin := t.TempDir()
	mockPi := filepath.Join(mockBin, "pi")
	mockScript := `#!/bin/sh
set -eu
echo "hello from mock pi" > target.txt
printf '%s\n' '{"type":"tool_execution_start","toolName":"write"}'
printf '%s\n' '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"STATUS: PASS\nFILES_MODIFIED: target.txt\nCHECKS: pass\nBLOCKER: none"}],"usage":{"input":120,"output":40,"cacheRead":80,"cost":{"total":0.005}}}}'
`
	if err := os.WriteFile(mockPi, []byte(mockScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", mockBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	planPath := filepath.Join(repo, ".agents", "PLAN.json")
	reviewPath := filepath.Join(repo, ".agents", "REVIEW.md")
	reportPath := filepath.Join(repo, ".agents", "last-run.json")
	statusPath := filepath.Join(repo, ".agents", "status.json")
	if err := os.MkdirAll(filepath.Dir(planPath), 0o755); err != nil {
		t.Fatal(err)
	}

	p := &plan.Plan{
		FeatureBranch: "feat/e2e-mock",
		BaseCommit:    baseHead,
		Model:         plan.DefaultModel,
		FinalChecks:   []string{"test -f target.txt"},
		Tasks: []plan.Task{
			{
				ID:                 "e2e-1",
				Wave:               1,
				Title:              "Create target.txt",
				Status:             plan.StatusTodo,
				Thinking:           "low",
				CommitMessage:      "feat: create target.txt",
				WritableFiles:      []string{"target.txt"},
				Requirements:       []string{"Create target.txt"},
				AcceptanceCriteria: []string{"target.txt exists"},
				TargetedChecks:     []string{"test -f target.txt"},
			},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatal(err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	cfg := Config{
		PlanPath:    planPath,
		ReviewPath:  reviewPath,
		ReportPath:  reportPath,
		StatusPath:  statusPath,
		Concurrency: 1,
		Timeout:     30 * time.Second,
		IdleTimeout: 10 * time.Second,
		AutoClean:   true,
	}
	if err := runCtx(context.Background(), cfg); err != nil {
		t.Fatalf("E2E runCtx failed: %v", err)
	}

	content, err := os.ReadFile(filepath.Join(repo, "target.txt"))
	if err != nil || strings.TrimSpace(string(content)) != "hello from mock pi" {
		t.Fatalf("expected integrated target.txt, got %q err=%v", string(content), err)
	}
	donePlan, err := plan.LoadPlanForRepo(repo, planPath)
	if err != nil {
		t.Fatal(err)
	}
	if donePlan.Tasks[0].Status != plan.StatusDone || donePlan.Tasks[0].CommitHash == "" {
		t.Fatalf("expected DONE task with commit hash, got %+v", donePlan.Tasks[0])
	}
	if _, err := os.Stat(reviewPath); err != nil {
		t.Fatalf("expected REVIEW.md to exist: %v", err)
	}
	if _, err := os.Stat(reportPath); err != nil {
		t.Fatalf("expected last-run.json to exist: %v", err)
	}
	hist, err := telemetry.LoadHistory(filepath.Join(repo, ".agents", "history.jsonl"))
	if err != nil || len(hist) != 1 || hist[0].TaskID != "e2e-1" || hist[0].Status != plan.StatusDone {
		t.Fatalf("expected 1 DONE history record, got %+v err=%v", hist, err)
	}
}

func TestPreflightNonPiRunnerWithoutPiInPATH(t *testing.T) {
	repo := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".worktrees/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repo, "add", ".gitignore")
	runTestGit(t, repo, "commit", "-m", "gitignore")
	runTestGit(t, repo, "checkout", "-b", "feat/non-pi")

	agentsDir := filepath.Join(repo, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "orchestrator.json"), []byte(`{
  "runner": "myagent",
  "runners": {
    "myagent": {
      "binary": "myagent-cli",
      "args": ["run", "{{prompt}}"]
    }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	mockBin := filepath.Join(binDir, "myagent-cli")
	if err := os.WriteFile(mockBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Restrict PATH to binDir + /usr/bin:/bin so `pi` is NOT in PATH.
	t.Setenv("PATH", binDir+":/usr/bin:/bin")

	p := &plan.Plan{
		FeatureBranch: "feat/non-pi",
		Tasks: []plan.Task{
			{ID: "T1", Wave: 1, Status: plan.StatusTodo},
		},
	}
	rc, err := plan.LoadRepoConfig(repo)
	if err != nil {
		t.Fatal(err)
	}
	plan.ApplyRepoConfigDefaults(p, rc)

	reg, err := buildWorkerRegistry(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := preflightWithRegistry(repo, Config{}, p, reg); err != nil {
		t.Fatalf("expected preflightWithRegistry to succeed without pi in PATH, got: %v", err)
	}

	// Missing binary for a task-level runner should fail clearly with runner & binary name.
	p.Tasks[0].Runner = "opencode"
	err = preflightWithRegistry(repo, Config{}, p, reg)
	if err == nil || !strings.Contains(err.Error(), `runner "opencode" binary "opencode" not found in PATH`) {
		t.Fatalf("expected missing opencode binary error, got: %v", err)
	}

	// Missing binary for FallbackRunner or EscalationChain should also fail preflight.
	p.Tasks[0].Runner = "myagent"
	p.Tasks[0].FallbackRunner = "codex"
	err = preflightWithRegistry(repo, Config{}, p, reg)
	if err == nil || !strings.Contains(err.Error(), `runner "codex" binary "codex" not found in PATH`) {
		t.Fatalf("expected missing fallback codex binary error, got: %v", err)
	}

	p.Tasks[0].FallbackRunner = ""
	p.Tasks[0].EscalationChain = []plan.EscalationTarget{{Runner: "claude", Model: "sonnet"}}
	err = preflightWithRegistry(repo, Config{}, p, reg)
	if err == nil || !strings.Contains(err.Error(), `runner "claude" binary "claude" not found in PATH`) {
		t.Fatalf("expected missing escalation claude binary error, got: %v", err)
	}

	// Plan-level FallbackRunner / EscalationChain should be checked when task has no override.
	p.Tasks[0].EscalationChain = nil
	p.FallbackRunner = "cursor"
	err = preflightWithRegistry(repo, Config{}, p, reg)
	if err == nil || !strings.Contains(err.Error(), `runner "cursor" binary "cursor-agent" not found in PATH`) {
		t.Fatalf("expected missing plan fallback cursor binary error, got: %v", err)
	}
}

func TestRootCmdRunnerExplicitFlagTracking(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantRunner string
		wantSet    bool
	}{
		{name: "default runner is not explicit", args: nil, wantRunner: "", wantSet: false},
		{name: "explicit runner flag", args: []string{"--runner", "opencode"}, wantRunner: "opencode", wantSet: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got Config
			cmd := newRootCmdWithRunner(context.Background(), func(_ context.Context, cfg Config) error {
				got = cfg
				return nil
			})
			var out strings.Builder
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("Execute() error: %v", err)
			}
			if got.Runner != tc.wantRunner || got.RunnerExplicit != tc.wantSet {
				t.Fatalf("Runner = %q explicit=%t, want %q explicit=%t", got.Runner, got.RunnerExplicit, tc.wantRunner, tc.wantSet)
			}
		})
	}
}

func TestCollectNeededRunnersRunnerPrecedence(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		plan *plan.Plan
		want []string
	}{
		{
			name: "explicit CLI runner overrides task and plan runners",
			cfg:  Config{Runner: "cli-runner", RunnerExplicit: true},
			plan: &plan.Plan{
				Runner: "plan-runner",
				Tasks:  []plan.Task{{ID: "T1", Runner: "task-runner"}},
			},
			want: []string{"cli-runner"},
		},
		{
			name: "implicit runner preserves task runner precedence",
			cfg:  Config{Runner: "pi"},
			plan: &plan.Plan{
				Runner: "plan-runner",
				Tasks:  []plan.Task{{ID: "T1", Runner: "task-runner"}},
			},
			want: []string{"task-runner"},
		},
		{
			name: "implicit runner preserves plan runner when task has none",
			cfg:  Config{Runner: "pi"},
			plan: &plan.Plan{
				Runner: "plan-runner",
				Tasks:  []plan.Task{{ID: "T1"}},
			},
			want: []string{"plan-runner"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := collectNeededRunners(tc.cfg, tc.plan)
			if len(got) != len(tc.want) {
				t.Fatalf("collectNeededRunners() = %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("collectNeededRunners() = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestPreflightFailsWhenSandboxWrapperMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	p := &plan.Plan{
		FeatureBranch: "feat/test",
		Tasks: []plan.Task{
			{ID: "T-1", Title: "one", Status: plan.StatusTodo},
		},
	}
	err := preflightWithRegistry(t.TempDir(), Config{Sandbox: true}, p, nil)
	if err == nil {
		t.Fatal("expected preflightWithRegistry to fail when -sandbox is enabled without OS sandbox wrapper")
	}
}

func TestSubcommandsRunStatusWatchCleanCheckAndLegacy(t *testing.T) {
	t.Run("run subcommand parses flags and legacy alias", func(t *testing.T) {
		var got Config
		cmd := newRootCmdWithRunner(context.Background(), func(_ context.Context, cfg Config) error { got = cfg; return nil })
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"run", "--max-tokens", "12345", "--plain", "--no-final-checks"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("run alias: %v", err)
		}
		if got.MaxTokens != 12345 || !got.Plain || !got.SkipFinal {
			t.Fatalf("unexpected cfg %+v", got)
		}
	})
	t.Run("bare root still runs", func(t *testing.T) {
		var got Config
		cmd := newRootCmdWithRunner(context.Background(), func(_ context.Context, cfg Config) error { got = cfg; return nil })
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"--skip-final"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("bare: %v", err)
		}
		if !got.SkipFinal {
			t.Fatalf("skip-final not propagated %+v", got)
		}
	})
	t.Run("status json and human", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "status.json")
		if err := os.WriteFile(p, []byte(`{"feature_branch":"feat/x","started_at":"","updated_at":"now","tasks":[{"id":"T1","wave":1,"status":"DONE","attempt":1,"max_attempts":3,"updated_at":"now"}]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := runStatus(&out, p, true); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), `"feature_branch"`) {
			t.Fatalf("json status: %s", out.String())
		}
		out.Reset()
		if err := runStatus(&out, p, false); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "T1") {
			t.Fatalf("human status: %s", out.String())
		}
	})
	t.Run("check unifies lint and dry-run", func(t *testing.T) {
		repo := initTestGitRepo(t)
		planPath := filepath.Join(repo, ".agents", "PLAN.json")
		if err := os.MkdirAll(filepath.Dir(planPath), 0o755); err != nil {
			t.Fatal(err)
		}
		p := &plan.Plan{FeatureBranch: "feat/check", Model: plan.DefaultModel, Tasks: []plan.Task{{ID: "T1", Wave: 1, Title: "One", Status: plan.StatusTodo, CommitMessage: "feat: one", WritableFiles: []string{"a.go"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"a"}, TargetedChecks: []string{"go test ./..."}}}}
		if err := plan.SavePlan(planPath, p); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		cmd := NewRootCmd(context.Background())
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"check", "--plan", planPath})
		// chdir so dry-run resolves repo root correctly
		orig, _ := os.Getwd()
		_ = os.Chdir(repo)
		defer func() { _ = os.Chdir(orig) }()
		if err := cmd.Execute(); err != nil {
			t.Fatalf("check: %v out=%s", err, out.String())
		}
	})
}

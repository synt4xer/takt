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
)

type failWriter struct {
	err error
}

func (w failWriter) Write(_ []byte) (int, error) {
	return 0, w.err
}

func TestDoctorHumanOutput_TableDriven(t *testing.T) {
	tests := []struct {
		name       string
		gitignore  string
		withFakePi bool
		wantErr    bool
		wantSub    string
	}{
		{
			name:       "healthy human report",
			gitignore:  ".worktrees/\n",
			withFakePi: true,
			wantErr:    false,
			wantSub:    "healthy=true",
		},
		{
			name:       "unhealthy human report",
			gitignore:  "",
			withFakePi: false,
			wantErr:    true,
			wantSub:    "healthy=false",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := initDoctorTestRepo(t, tc.gitignore)
			binDir := t.TempDir()
			if tc.withFakePi {
				if err := os.WriteFile(filepath.Join(binDir, "pi"), []byte("#!/bin/sh\necho \"pi 1.0.0\"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			} else {
				t.Setenv("PATH", binDir)
			}

			origWD, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir(repo); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chdir(origWD) })

			var outBuf, errBuf bytes.Buffer
			cmd := NewRootCmd(context.Background())
			cmd.SetOut(&outBuf)
			cmd.SetErr(&errBuf)
			cmd.SetArgs([]string{"doctor", "--runner", "pi"})

			err = cmd.Execute()
			if (err != nil) != tc.wantErr {
				t.Fatalf("doctor err=%v, wantErr=%v", err, tc.wantErr)
			}
			if !strings.Contains(outBuf.String(), tc.wantSub) {
				t.Fatalf("expected %q in output:\n%s", tc.wantSub, outBuf.String())
			}
		})
	}
}

func TestLintAndPlanOptimizeHumanAndJSON(t *testing.T) {
	dir := t.TempDir()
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

func TestRunPlanOptimizeTableDriven(t *testing.T) {
	optimalPlan := func() *plan.Plan {
		return &plan.Plan{
			FeatureBranch: "feat/opt-optimal",
			Tasks: []plan.Task{{
				ID:            "T1",
				Wave:          1,
				Title:         "Task one",
				Status:        plan.StatusTodo,
				CommitMessage: "feat: task one",
				WritableFiles: []string{"a.go"},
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

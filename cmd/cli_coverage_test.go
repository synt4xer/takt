package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
)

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

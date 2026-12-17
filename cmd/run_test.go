package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/scheduler"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/worker"
)

func testBasePlan(status string) *plan.Plan {
	return &plan.Plan{
		FeatureBranch: "feat/test",
		FinalChecks:   []string{"echo ok"},
		Tasks: []plan.Task{
			{ID: "T1", Wave: 1, Status: status, Title: "Test task"},
		},
	}
}

func testStubRunDeps(repoRoot string, p *plan.Plan) runDeps {
	return runDeps{
		getwd: func() (string, error) { return repoRoot, nil },
		cleanWorktree: func(string, string, func(string)) error {
			return nil
		},
		pruneStale: func(string, string) error { return nil },
		watchStatus: func(context.Context, string, time.Duration) error {
			return nil
		},
		readFile: os.ReadFile,
		loadPlan: func(string, string) (*plan.Plan, error) {
			return p, nil
		},
		savePlan: func(string, *plan.Plan) error { return nil },
		buildRegistry: func(string) (*worker.Registry, error) {
			return worker.NewRegistry(), nil
		},
		runDryRun:   func(string, Config, *plan.Plan) error { return nil },
		acquireLock: func(string) (func(), error) { return func() {}, nil },
		preflight:   func(string, Config, *plan.Plan, *worker.Registry) error { return nil },
		runDAG: func(_ context.Context, _ string, _ scheduler.RunConfig, pl *plan.Plan, _ string, _ map[string]telemetry.TaskExecStats, _ *ui.StatusTracker, _ string, _ *worker.Registry) error {
			for i := range pl.Tasks {
				pl.Tasks[i].Status = plan.StatusDone
			}
			return nil
		},
		runSingleTask: func(_ context.Context, _ string, _ scheduler.RunConfig, pl *plan.Plan, _ string, _ map[string]telemetry.TaskExecStats, _ *ui.StatusTracker, _ string, _ *worker.Registry) error {
			for i := range pl.Tasks {
				pl.Tasks[i].Status = plan.StatusDone
			}
			return nil
		},
		runShellCommand: func(context.Context, string, string, []string) (string, error) {
			return "ok\n", nil
		},
	}
}

func TestRunWithDeps(t *testing.T) {
	t.Run("early exits and validation", func(t *testing.T) {
		tmp := t.TempDir()
		cases := []struct {
			name    string
			cfg     Config
			setup   func(*runDeps)
			wantErr string
		}{
			{
				name: "getwd error",
				cfg:  Config{},
				setup: func(d *runDeps) {
					d.getwd = func() (string, error) { return "", errors.New("boom") }
				},
				wantErr: "getwd: boom",
			},
			{
				name: "clean worktree path",
				cfg:  Config{CleanID: "T1"},
				setup: func(d *runDeps) {
					d.cleanWorktree = func(_ string, id string, onClean func(string)) error {
						if id != "T1" {
							t.Fatalf("got clean id %q, want T1", id)
						}
						onClean(id)
						return nil
					}
				},
			},
			{
				name: "prune stale path",
				cfg:  Config{PruneStale: true, PlanPath: "PLAN.json"},
			},
			{
				name: "watch path",
				cfg:  Config{Watch: true, StatusPath: "status.json"},
			},
			{
				name:    "invalid events format",
				cfg:     Config{Events: "xml"},
				wantErr: "invalid -events",
			},
			{
				name:    "missing feedback file",
				cfg:     Config{Feedback: filepath.Join(tmp, "missing.md"), Events: ui.EventFormatText},
				wantErr: "read feedback",
			},
			{
				name: "dry run path",
				cfg:  Config{DryRun: true, Events: ui.EventFormatText},
			},
			{
				name: "acquire lock error",
				cfg:  Config{Events: ui.EventFormatText},
				setup: func(d *runDeps) {
					d.acquireLock = func(string) (func(), error) { return nil, errors.New("locked") }
				},
				wantErr: "locked",
			},
			{
				name: "preflight error",
				cfg:  Config{Events: ui.EventFormatText},
				setup: func(d *runDeps) {
					d.preflight = func(string, Config, *plan.Plan, *worker.Registry) error { return errors.New("bad preflight") }
				},
				wantErr: "bad preflight",
			},
			{
				name: "save plan error",
				cfg:  Config{Events: ui.EventFormatText},
				setup: func(d *runDeps) {
					d.savePlan = func(string, *plan.Plan) error { return errors.New("disk full") }
				},
				wantErr: "disk full",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				deps := testStubRunDeps(tmp, testBasePlan(plan.StatusTodo))
				if tc.setup != nil {
					tc.setup(&deps)
				}
				err := runWithDeps(context.Background(), tc.cfg, deps)
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("got err=%v, want substring %q", err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
		}
	})

	t.Run("dag single task final checks auto clean and report", func(t *testing.T) {
		tmp := t.TempDir()
		fbPath := filepath.Join(tmp, "feedback.md")
		if err := os.WriteFile(fbPath, []byte("  fix lint  \n"), 0o644); err != nil {
			t.Fatal(err)
		}
		reportPath := filepath.Join(tmp, "report.json")

		var dagCalled, singleCalled, finalCalled bool
		var cleaned []string
		deps := testStubRunDeps(tmp, testBasePlan(plan.StatusTodo))
		deps.runDAG = func(_ context.Context, _ string, _ scheduler.RunConfig, pl *plan.Plan, fb string, _ map[string]telemetry.TaskExecStats, _ *ui.StatusTracker, _ string, _ *worker.Registry) error {
			dagCalled = true
			if fb != "fix lint" {
				t.Fatalf("expected trimmed feedback, got %q", fb)
			}
			pl.Tasks[0].Status = plan.StatusDone
			return nil
		}
		deps.runShellCommand = func(_ context.Context, _ string, cmd string, _ []string) (string, error) {
			finalCalled = true
			return "", nil
		}
		deps.cleanWorktree = func(_ string, id string, onClean func(string)) error {
			cleaned = append(cleaned, id)
			onClean(id)
			return nil
		}

		cfg := Config{
			Feedback:   fbPath,
			ReportPath: reportPath,
			AutoClean:  true,
			Events:     ui.EventFormatText,
		}
		if err := runWithDeps(context.Background(), cfg, deps); err != nil {
			t.Fatalf("runWithDeps DAG failed: %v", err)
		}
		if !dagCalled || !finalCalled || len(cleaned) != 1 || cleaned[0] != "T1" {
			t.Fatalf("unexpected call flags: dag=%v final=%v cleaned=%v", dagCalled, finalCalled, cleaned)
		}
		if _, err := os.Stat(reportPath); err != nil {
			t.Fatalf("expected report file %q: %v", reportPath, err)
		}

		// Single task path + final check failure
		deps2 := testStubRunDeps(tmp, testBasePlan(plan.StatusTodo))
		deps2.runSingleTask = func(_ context.Context, _ string, _ scheduler.RunConfig, pl *plan.Plan, _ string, _ map[string]telemetry.TaskExecStats, _ *ui.StatusTracker, _ string, _ *worker.Registry) error {
			singleCalled = true
			pl.Tasks[0].Status = plan.StatusDone
			return nil
		}
		deps2.runShellCommand = func(context.Context, string, string, []string) (string, error) {
			return "check failed\n", errors.New("exit 1")
		}
		err := runWithDeps(context.Background(), Config{TaskID: "T1", Events: ui.EventFormatText}, deps2)
		if !singleCalled || err == nil || !strings.Contains(err.Error(), "final_check") {
			t.Fatalf("expected singleCalled=true and final_check error, got single=%v err=%v", singleCalled, err)
		}
	})
}

func TestPruneStaleTableDriven(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T) (repo, planPath string)
		wantErrSub string
		verify     func(t *testing.T, repo string)
	}{
		{
			name: "missing plan warns and succeeds",
			setup: func(t *testing.T) (string, string) {
				t.Helper()
				repo := initTestGitRepo(t)
				return repo, filepath.Join(repo, ".agents", "missing-plan.json")
			},
		},
		{
			name: "invalid plan json returns error",
			setup: func(t *testing.T) (string, string) {
				t.Helper()
				repo := initTestGitRepo(t)
				planPath := filepath.Join(repo, ".agents", "PLAN.json")
				if err := os.MkdirAll(filepath.Dir(planPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(planPath, []byte("{invalid"), 0o644); err != nil {
					t.Fatal(err)
				}
				return repo, planPath
			},
			wantErrSub: "parse plan",
		},
		{
			name: "prunes done and orphan worktrees while keeping active",
			setup: func(t *testing.T) (string, string) {
				t.Helper()
				repo := initTestGitRepo(t)
				runTestGit(t, repo, "worktree", "add", "-b", "wt/T1", filepath.Join(repo, ".worktrees", "T1"))
				runTestGit(t, repo, "worktree", "add", "-b", "wt/T2", filepath.Join(repo, ".worktrees", "T2"))
				if err := os.MkdirAll(filepath.Join(repo, ".worktrees", "ORPHAN"), 0o755); err != nil {
					t.Fatal(err)
				}
				logsDir := filepath.Join(repo, ".agents", "logs")
				if err := os.MkdirAll(logsDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(logsDir, "ORPHAN.log"), []byte("stale"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(logsDir, "T2.log"), []byte("keep"), 0o644); err != nil {
					t.Fatal(err)
				}
				planPath := filepath.Join(repo, ".agents", "PLAN.json")
				pl := &plan.Plan{
					FeatureBranch: "feat/prune-table",
					Tasks: []plan.Task{
						{ID: "", Wave: 1, Title: "Ignored task", Status: plan.StatusTodo},
						{ID: "T1", Wave: 1, Title: "Done task", Status: plan.StatusDone, CommitMessage: "feat: t1", WritableFiles: []string{"a.go"}},
						{ID: "T2", Wave: 1, Title: "Active task", Status: plan.StatusTodo, CommitMessage: "feat: t2", WritableFiles: []string{"b.go"}},
					},
				}
				if err := plan.SavePlan(planPath, pl); err != nil {
					t.Fatal(err)
				}
				return repo, planPath
			},
			verify: func(t *testing.T, repo string) {
				t.Helper()
				if _, err := os.Stat(filepath.Join(repo, ".worktrees", "T1")); !os.IsNotExist(err) {
					t.Fatalf("expected DONE worktree T1 to be removed")
				}
				if _, err := os.Stat(filepath.Join(repo, ".worktrees", "ORPHAN")); !os.IsNotExist(err) {
					t.Fatalf("expected orphan worktree ORPHAN to be removed")
				}
				if _, err := os.Stat(filepath.Join(repo, ".worktrees", "T2")); err != nil {
					t.Fatalf("expected active worktree T2 to remain, got err: %v", err)
				}
				if _, err := os.Stat(filepath.Join(repo, ".agents", "logs", "ORPHAN.log")); !os.IsNotExist(err) {
					t.Fatalf("expected ORPHAN.log to be pruned")
				}
				if _, err := os.Stat(filepath.Join(repo, ".agents", "logs", "T2.log")); err != nil {
					t.Fatalf("expected active T2.log to remain, got err: %v", err)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo, planPath := tc.setup(t)
			err := pruneStale(repo, planPath)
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
				t.Fatalf("pruneStale failed: %v", err)
			}
			if tc.verify != nil {
				tc.verify(t, repo)
			}
		})
	}
}

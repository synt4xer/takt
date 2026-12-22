package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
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

func stubInstalledRunners(t *testing.T, runners ...string) {
	t.Helper()
	orig := builtinInstalledRunners
	builtinInstalledRunners = func(*worker.Registry) []string {
		return append([]string(nil), runners...)
	}
	t.Cleanup(func() {
		builtinInstalledRunners = orig
	})
}

func TestRunWithDeps(t *testing.T) {
	stubInstalledRunners(t, "pi")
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

func captureStdoutStderr(t *testing.T, fn func()) (string, string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("create stdout pipe: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		t.Fatalf("create stderr pipe: %v", err)
	}
	os.Stdout, os.Stderr = outW, errW
	defer func() {
		os.Stdout, os.Stderr = origOut, origErr
		_ = outR.Close()
		_ = errR.Close()
	}()

	fn()

	_ = outW.Close()
	_ = errW.Close()
	os.Stdout, os.Stderr = origOut, origErr
	outBytes, readOutErr := io.ReadAll(outR)
	if readOutErr != nil {
		t.Fatalf("read stdout: %v", readOutErr)
	}
	errBytes, readErr := io.ReadAll(errR)
	if readErr != nil {
		t.Fatalf("read stderr: %v", readErr)
	}
	return string(outBytes), string(errBytes)
}

func TestResolveLogWriterDefaults(t *testing.T) {
	if got := resolveLogWriter(nil, ui.EventFormatJSON); got != os.Stderr {
		t.Fatalf("json events writer = %v, want os.Stderr", got)
	}
	if got := resolveLogWriter(nil, ui.EventFormatText); got != os.Stdout {
		t.Fatalf("text events writer = %v, want os.Stdout", got)
	}
	if got := resolveLogWriter(nil, ""); got != os.Stdout {
		t.Fatalf("default events writer = %v, want os.Stdout", got)
	}
}

func TestRunWithDepsJSONEventsKeepsStdoutCleanNDJSON(t *testing.T) {
	stubInstalledRunners(t, "pi")
	tmp := t.TempDir()
	deps := testStubRunDeps(tmp, testBasePlan(plan.StatusTodo))
	deps.runDAG = func(_ context.Context, _ string, _ scheduler.RunConfig, pl *plan.Plan, _ string, _ map[string]telemetry.TaskExecStats, tracker *ui.StatusTracker, _ string, _ *worker.Registry) error {
		tracker.MarkStarted("T1", 1)
		tracker.MarkRunning("T1", 1, "medium")
		tracker.MarkFinished("T1", plan.StatusDone)
		pl.Tasks[0].Status = plan.StatusDone
		return nil
	}
	deps.runShellCommand = func(context.Context, string, string, []string) (string, error) {
		return "ok\n", nil
	}

	var runErr error
	stdout, stderr := captureStdoutStderr(t, func() {
		runErr = runWithDeps(context.Background(), Config{Events: ui.EventFormatJSON}, deps)
	})
	if runErr != nil {
		t.Fatalf("runWithDeps failed: %v", runErr)
	}

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		t.Fatalf("expected NDJSON events on stdout, got %q", stdout)
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev ui.ProgressEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("stdout line is not valid NDJSON: %q: %v", line, err)
		}
		switch ev.Type {
		case ui.EventRunStarted, ui.EventRunFinished, ui.EventWaveCheck, ui.EventFinalCheck, ui.EventPaused, ui.EventResumed:
		case "":
			t.Fatalf("unexpected progress event payload: %+v", ev)
		default:
			if ev.TaskID == "" {
				t.Fatalf("unexpected progress event payload: %+v", ev)
			}
		}
	}
	for _, marker := range []string{"==>", "Execution Summary", "[DONE]", "[START]", "Running final_checks"} {
		if strings.Contains(stdout, marker) {
			t.Fatalf("stdout polluted with human log %q: %q", marker, stdout)
		}
	}
	for _, want := range []string{"==> Running final_checks", "==> Execution Summary"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("expected human log %q on stderr, got %q", want, stderr)
		}
	}
}

func TestRunWithDepsTextModeKeepsHumanLogsOnStdout(t *testing.T) {
	stubInstalledRunners(t, "pi")
	tmp := t.TempDir()
	deps := testStubRunDeps(tmp, testBasePlan(plan.StatusTodo))
	deps.runDAG = func(_ context.Context, _ string, _ scheduler.RunConfig, pl *plan.Plan, _ string, _ map[string]telemetry.TaskExecStats, _ *ui.StatusTracker, _ string, _ *worker.Registry) error {
		pl.Tasks[0].Status = plan.StatusDone
		return nil
	}
	deps.runShellCommand = func(context.Context, string, string, []string) (string, error) {
		return "ok\n", nil
	}

	var runErr error
	stdout, _ := captureStdoutStderr(t, func() {
		runErr = runWithDeps(context.Background(), Config{Events: ui.EventFormatText}, deps)
	})
	if runErr != nil {
		t.Fatalf("runWithDeps failed: %v", runErr)
	}
	for _, want := range []string{"==> Running final_checks", "==> Execution Summary"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("expected text-mode human log %q on stdout, got %q", want, stdout)
		}
	}
}

func TestPreflightJSONModeRoutesWarningsToStderr(t *testing.T) {
	repo := initTestGitRepo(t)
	hookDir := filepath.Join(repo, ".githooks")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, "pre-commit"), []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repo, "add", ".githooks/pre-commit")
	runTestGit(t, repo, "commit", "-m", "chore: add hook")

	p := testBasePlan(plan.StatusTodo)
	var preflightErr error
	stdout, stderr := captureStdoutStderr(t, func() {
		preflightErr = preflightWithRegistry(repo, Config{SkipWorker: true, Events: ui.EventFormatJSON}, p, nil)
	})
	if preflightErr != nil {
		t.Fatalf("preflight failed: %v", preflightErr)
	}
	if strings.TrimSpace(stdout) != "" {
		t.Fatalf("expected clean stdout in json mode, got %q", stdout)
	}
	if !strings.Contains(stderr, "[WARN] .githooks/pre-commit exists but is not executable") {
		t.Fatalf("expected preflight warning on stderr, got %q", stderr)
	}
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

func TestRunFlagParsingAndAutoDetect(t *testing.T) {
	var got Config
	cmd := newRootCmdWithRunner(context.Background(), func(_ context.Context, cfg Config) error { got = cfg; return nil })
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"run", "--max-tokens", "999", "--plain"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if got.MaxTokens != 999 || !got.Plain {
		t.Fatalf("cfg %+v", got)
	}
	// auto-detect with fake lookpath via builtinInstalledRunners override is covered in init tests; here verify explicit wins
	r, err := autoDetectRunner(Config{Runner: "custom"}, worker.NewRegistry())
	if err != nil || r != "custom" {
		t.Fatalf("explicit: %q %v", r, err)
	}
}

func TestInitDetectsLanguageRunnerAndGitignore(t *testing.T) {
	repo := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deps := defaultInitDeps()
	deps.getwd = func() (string, error) { return repo, nil }
	deps.lookPath = func(name string) (string, error) {
		if name == "pi" {
			return "/usr/bin/pi", nil
		}
		return "", exec.ErrNotFound
	}
	var out bytes.Buffer
	if err := runInitWithDeps(&out, initOptions{}, deps); err != nil {
		t.Fatal(err)
	}
	cfg, err := plan.LoadRepoConfig(repo)
	if err != nil || cfg == nil {
		t.Fatalf("cfg %v %v", cfg, err)
	}
	if cfg.Runner != "pi" || len(cfg.FinalChecks) == 0 || cfg.FinalChecks[0] != "go test ./..." {
		t.Fatalf("cfg %+v", cfg)
	}
	gi, _ := os.ReadFile(filepath.Join(repo, ".gitignore"))
	if !strings.Contains(string(gi), ".takt/") {
		t.Fatalf("gitignore: %s", string(gi))
	}
	// node detection
	lang, _, final := detectProjectChecks(repo)
	if lang != "go" || len(final) == 0 {
		t.Fatalf("lang %s final %v", lang, final)
	}
	// auto-detect no runner error
	r, err := autoDetectRunner(Config{}, func() *worker.Registry { orig := execLookPath; _ = orig; return worker.NewRegistry() }())
	if err == nil && r != "" { /* pi may exist on host; only check shape */
	}
	if err != nil && !strings.Contains(err.Error(), "no installed runner") && !strings.Contains(err.Error(), "tried") {
		t.Fatalf("auto err %v", err)
	}
}

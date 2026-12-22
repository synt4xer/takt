package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

func captureSchedulerStdoutStderr(t *testing.T, fn func()) (string, string) {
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

func TestRunConfigLogWriterDefaults(t *testing.T) {
	if got := (RunConfig{}).logWriter(); got != os.Stdout {
		t.Fatalf("default log writer = %v, want os.Stdout", got)
	}
	if got := (RunConfig{Events: ui.EventFormatText}).logWriter(); got != os.Stdout {
		t.Fatalf("text log writer = %v, want os.Stdout", got)
	}
	if got := (RunConfig{Events: ui.EventFormatJSON}).logWriter(); got != os.Stderr {
		t.Fatalf("json log writer = %v, want os.Stderr", got)
	}
	var buf strings.Builder
	if got := (RunConfig{Events: ui.EventFormatJSON, LogWriter: &buf}).logWriter(); got != &buf {
		t.Fatalf("explicit log writer was not honored")
	}
}

func assertCleanNDJSON(t *testing.T, stdout string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		t.Fatalf("expected NDJSON progress events on stdout, got %q", stdout)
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
	for _, marker := range []string{"==>", "[START]", "[DONE]", "[BLOCKED]", "[CACHE]", "attempt "} {
		if strings.Contains(stdout, marker) {
			t.Fatalf("stdout polluted with human log %q: %q", marker, stdout)
		}
	}
}

func TestRunDAGJSONModeKeepsStdoutCleanNDJSON(t *testing.T) {
	t.Setenv("TAKT_NO_CHECK_CACHE", "1")
	repo := initSchedulerTestGitRepo(t)
	planPath := filepath.Join(repo, "PLAN.json")
	p := &plan.Plan{
		Runner:     "stub",
		WaveChecks: []string{"echo gatejson"},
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

	var runErr error
	stdout, stderr := captureSchedulerStdoutStderr(t, func() {
		tracker := ui.NewStatusTrackerWithEvents("", "feat/test", []ui.TaskInit{{ID: "T1", Wave: 1}}, plan.MaxAttempts, ui.NewEventEmitter(os.Stdout, ui.EventFormatJSON))
		cfg := RunConfig{
			PlanPath:    planPath,
			ReviewPath:  filepath.Join(repo, ".agents", "REVIEW.md"),
			Concurrency: 1,
			Runner:      "stub",
			Timeout:     10 * time.Second,
			Events:      ui.EventFormatJSON,
		}
		runErr = RunDAG(context.Background(), repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, tracker, "run-json", reg)
	})
	if runErr != nil {
		t.Fatalf("RunDAG failed: %v", runErr)
	}
	assertCleanNDJSON(t, stdout)
	for _, want := range []string{"==> Running DAG scheduler", "[START] T1", "[DONE] T1", "==> Running wave_checks (wave 1)"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("expected human log %q on stderr, got %q", want, stderr)
		}
	}
}

func TestRunSingleTaskJSONModeKeepsStdoutCleanNDJSON(t *testing.T) {
	t.Setenv("TAKT_NO_CHECK_CACHE", "1")
	repo := initSchedulerTestGitRepo(t)
	planPath := filepath.Join(repo, "PLAN.json")
	p := &plan.Plan{
		Runner: "stub",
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

	var runErr error
	stdout, stderr := captureSchedulerStdoutStderr(t, func() {
		tracker := ui.NewStatusTrackerWithEvents("", "feat/test", []ui.TaskInit{{ID: "T1", Wave: 1}}, plan.MaxAttempts, ui.NewEventEmitter(os.Stdout, ui.EventFormatJSON))
		cfg := RunConfig{
			PlanPath:    planPath,
			ReviewPath:  filepath.Join(repo, ".agents", "REVIEW.md"),
			Concurrency: 1,
			TaskID:      "T1",
			Runner:      "stub",
			Timeout:     10 * time.Second,
			Events:      ui.EventFormatJSON,
		}
		runErr = RunSingleTask(context.Background(), repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, tracker, "run-single-json", reg)
	})
	if runErr != nil {
		t.Fatalf("RunSingleTask failed: %v", runErr)
	}
	assertCleanNDJSON(t, stdout)
	for _, want := range []string{"==> Wave 1 (1 task(s))", "[DONE] T1"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("expected human log %q on stderr, got %q", want, stderr)
		}
	}
}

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

func TestRunDAGDefersOverlappingTaskUntilRunningTaskFinishes(t *testing.T) {
	repo := initSchedulerTestGitRepo(t)
	planPath := filepath.Join(repo, "PLAN.json")
	p := &plan.Plan{
		Runner: "stub",
		Tasks: []plan.Task{
			{ID: "T1", Title: "Slow task one", Wave: 1, Status: plan.StatusTodo, CommitMessage: "feat: slow task one", WritableFiles: []string{"shared.go"}, TargetedChecks: []string{"test -f shared.go"}},
			{ID: "T2", Title: "Overlapping task two", Wave: 1, Status: plan.StatusTodo, CommitMessage: "feat: overlapping task two", WritableFiles: []string{"./shared.go"}, TargetedChecks: []string{"test -f shared.go"}},
			{ID: "T3", Title: "Fast disjoint task", Wave: 1, Status: plan.StatusTodo, CommitMessage: "feat: fast disjoint task", WritableFiles: []string{"other.go"}, TargetedChecks: []string{"test -f other.go"}},
		},
	}
	if err := plan.SavePlan(planPath, p); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}

	t1Started := make(chan struct{})
	t2Started := make(chan struct{})
	t3Done := make(chan struct{})
	releaseT1 := make(chan struct{})
	reg := worker.NewRegistry()
	reg.Register(&stubWorkerAdapter{
		name: "stub",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			switch req.TaskID {
			case "T1":
				if err := os.WriteFile(filepath.Join(req.WorkDir, "shared.go"), []byte("package main\n// T1\n"), 0o644); err != nil {
					return worker.RunResult{}, err
				}
				close(t1Started)
				<-releaseT1
			case "T2":
				close(t2Started)
				if err := os.WriteFile(filepath.Join(req.WorkDir, "shared.go"), []byte("package main\n// T2\n"), 0o644); err != nil {
					return worker.RunResult{}, err
				}
			case "T3":
				if err := os.WriteFile(filepath.Join(req.WorkDir, "other.go"), []byte("package main\n// T3\n"), 0o644); err != nil {
					return worker.RunResult{}, err
				}
				close(t3Done)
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
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- RunDAG(context.Background(), repo, cfg, p, "", map[string]telemetry.TaskExecStats{}, nil, "run-overlap-defer", reg)
	}()

	waitFor := func(name string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", name)
		}
	}
	waitFor("T1 start", t1Started)
	waitFor("T3 completion", t3Done)

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(repo, "other.go")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for T3 integration")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Give the DAG loop a chance to process T3 completion and schedule the next tick.
	time.Sleep(250 * time.Millisecond)

	earlyT2 := false
	select {
	case <-t2Started:
		earlyT2 = true
	default:
	}
	close(releaseT1)

	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("RunDAG failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for RunDAG to finish")
	}
	if earlyT2 {
		t.Fatal("T2 started while overlapping T1 was still running")
	}
	select {
	case <-t2Started:
	default:
		t.Fatal("expected T2 to run after T1 finished")
	}
	for _, task := range p.Tasks {
		if task.Status != plan.StatusDone {
			t.Fatalf("expected %s DONE, got %s", task.ID, task.Status)
		}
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

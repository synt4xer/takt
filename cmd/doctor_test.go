package main

import (
	"bytes"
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
	"github.com/synt4xer/takt/internal/worker"
)

func initDoctorTestRepo(t *testing.T, gitignore string) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if gitignore != "" {
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(gitignore), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")
	return dir
}

func TestRunDoctorHealthyRepoAndFakeRunner(t *testing.T) {
	repo := initDoctorTestRepo(t, ".worktrees/\n")
	binDir := t.TempDir()
	fakePi := filepath.Join(binDir, "pi")
	if err := os.WriteFile(fakePi, []byte("#!/bin/sh\necho \"pi 9.9.9-test\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	report := RunDoctor(context.Background(), DoctorOptions{
		RepoRoot:     repo,
		PlanPath:     ".agents/PLAN.json",
		Runner:       "pi",
		ProbeVersion: true,
		ProbeTimeout: 5 * time.Second,
	})

	if !report.Healthy {
		t.Fatalf("expected healthy doctor report, got errors=%d checks=%+v runners=%+v", report.Summary.Error, report.Checks, report.Runners)
	}
	if len(report.Runners) != 1 {
		t.Fatalf("expected 1 runner diagnostic, got %d", len(report.Runners))
	}
	r := report.Runners[0]
	if !r.Available || r.Version != "pi 9.9.9-test" || r.Status != DoctorOK {
		t.Fatalf("unexpected runner diagnostic: %+v", r)
	}
}

func TestRunDoctorDetectsMissingGitignoreAndMissingRunner(t *testing.T) {
	repo := initDoctorTestRepo(t, "")
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	binDir := t.TempDir()
	if err := os.Symlink(gitBin, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	report := RunDoctor(context.Background(), DoctorOptions{
		RepoRoot:     repo,
		PlanPath:     ".agents/PLAN.json",
		Runner:       "opencode",
		Sandbox:      true,
		ProbeVersion: true,
	})

	if report.Healthy {
		t.Fatalf("expected unhealthy report, got %+v", report)
	}
	if report.Summary.Error < 3 {
		t.Fatalf("expected at least 3 errors (worktrees_gitignore, os_sandbox, opencode runner), got %d", report.Summary.Error)
	}
	var sawGitignoreErr bool
	for _, c := range report.Checks {
		if c.Name == "worktrees_gitignore" && c.Status == DoctorError {
			sawGitignoreErr = true
		}
	}
	if !sawGitignoreErr {
		t.Fatalf("expected worktrees_gitignore error check, got %+v", report.Checks)
	}
	if len(report.Runners) != 1 || report.Runners[0].Status != DoctorError || !strings.Contains(report.Runners[0].Message, "not found in PATH") {
		t.Fatalf("expected missing runner error, got %+v", report.Runners)
	}
}

func TestRunDoctorAllRunnersWithCustomConfig(t *testing.T) {
	repo := initDoctorTestRepo(t, ".worktrees/\n")
	agentsDir := filepath.Join(repo, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{"runners":{"myrunner":{"binary":"myrunner-bin","args":["--prompt","{prompt}"]}}}`
	if err := os.WriteFile(filepath.Join(agentsDir, "orchestrator.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "myrunner-bin"), []byte("#!/bin/sh\necho \"myrunner 1.0\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "pi"), []byte("#!/bin/sh\necho \"pi 1.0\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	report := RunDoctor(context.Background(), DoctorOptions{
		RepoRoot:     repo,
		AllRunners:   true,
		Runner:       "pi",
		ProbeVersion: true,
	})

	if !report.Healthy {
		t.Fatalf("expected healthy all-runners report, got errors=%d checks=%+v runners=%+v", report.Summary.Error, report.Checks, report.Runners)
	}
	var foundCustom bool
	for _, r := range report.Runners {
		if r.Name == "myrunner" {
			foundCustom = true
			if !r.Available || r.Version != "myrunner 1.0" || r.Status != DoctorOK {
				t.Fatalf("unexpected custom runner diagnostic: %+v", r)
			}
		}
	}
	if !foundCustom {
		t.Fatalf("expected custom runner 'myrunner' in all-runners report: %+v", report.Runners)
	}
}

func setupIsolatedDoctorPATH(t *testing.T, binaries ...string) {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	binDir := t.TempDir()
	if err := os.Symlink(gitBin, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	for _, name := range binaries {
		script := "#!/bin/sh\necho \"" + name + " 1.0.0\"\n"
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)
}

func TestRunDoctorAllRunnersHealthyWithOnlyActiveRunnerAvailable(t *testing.T) {
	repo := initDoctorTestRepo(t, ".worktrees/\n")
	setupIsolatedDoctorPATH(t, "pi")

	report := RunDoctor(context.Background(), DoctorOptions{
		RepoRoot:     repo,
		AllRunners:   true,
		Runner:       "pi",
		ProbeVersion: true,
	})

	if !report.Healthy {
		t.Fatalf("expected healthy all-runners report, got errors=%d checks=%+v runners=%+v", report.Summary.Error, report.Checks, report.Runners)
	}
	var foundPi bool
	missingOptional := 0
	for _, r := range report.Runners {
		if r.Status == DoctorError {
			t.Fatalf("unexpected runner error in all-runners report: %+v", r)
		}
		if r.Name == "pi" {
			foundPi = true
			if !r.Available || r.Status != DoctorOK {
				t.Fatalf("expected active pi runner ok, got %+v", r)
			}
			continue
		}
		if !r.Available {
			missingOptional++
			if r.Status != DoctorInfo {
				t.Fatalf("expected missing optional runner %q status info, got %+v", r.Name, r)
			}
		}
	}
	if !foundPi {
		t.Fatalf("expected active pi runner in report: %+v", report.Runners)
	}
	if missingOptional == 0 {
		t.Fatalf("expected at least one missing optional runner in report: %+v", report.Runners)
	}
}

func TestRunDoctorAllRunnersFailsWhenZeroRunnersAvailable(t *testing.T) {
	repo := initDoctorTestRepo(t, ".worktrees/\n")
	setupIsolatedDoctorPATH(t)

	report := RunDoctor(context.Background(), DoctorOptions{
		RepoRoot:     repo,
		AllRunners:   true,
		Runner:       "pi",
		ProbeVersion: false,
	})

	if report.Healthy {
		t.Fatalf("expected unhealthy all-runners report with zero available runners, got %+v", report)
	}
	if c := findDoctorCheck(report, "all_runners"); c == nil || c.Status != DoctorError {
		t.Fatalf("expected all_runners error check, got %+v", report.Checks)
	}
	var foundActiveErr bool
	for _, r := range report.Runners {
		if r.Name == "pi" {
			foundActiveErr = true
			if r.Status != DoctorError || r.Available {
				t.Fatalf("expected active pi runner error, got %+v", r)
			}
		}
	}
	if !foundActiveErr {
		t.Fatalf("expected pi runner diagnostic in report: %+v", report.Runners)
	}
}

func TestRunDoctorAllRunnersFailsWhenActivePlanRunnerMissing(t *testing.T) {
	repo := initDoctorTestRepo(t, ".worktrees/\n")
	p := &plan.Plan{
		FeatureBranch: "feat/doctor",
		Tasks: []plan.Task{{
			ID:                 "T1",
			Wave:               1,
			Title:              "Task one",
			Status:             plan.StatusTodo,
			Runner:             "opencode",
			CommitMessage:      "feat: task one",
			WritableFiles:      []string{"a.go"},
			Requirements:       []string{"implement a"},
			AcceptanceCriteria: []string{"tests pass"},
			TargetedChecks:     []string{"go test ./..."},
		}},
	}
	if err := plan.SavePlan(filepath.Join(repo, ".agents", "PLAN.json"), p); err != nil {
		t.Fatal(err)
	}
	setupIsolatedDoctorPATH(t, "pi")

	report := RunDoctor(context.Background(), DoctorOptions{
		RepoRoot:     repo,
		PlanPath:     ".agents/PLAN.json",
		AllRunners:   true,
		ProbeVersion: false,
	})

	if report.Healthy {
		t.Fatalf("expected unhealthy all-runners report when active plan runner is missing, got %+v", report)
	}
	var foundOpenCodeErr bool
	for _, r := range report.Runners {
		if r.Name == "opencode" {
			foundOpenCodeErr = true
			if r.Status != DoctorError || r.Available {
				t.Fatalf("expected active plan runner opencode error, got %+v", r)
			}
		}
	}
	if !foundOpenCodeErr {
		t.Fatalf("expected opencode runner diagnostic in report: %+v", report.Runners)
	}
}

type concurrentDoctorProber struct {
	mu         sync.Mutex
	probeCalls map[string]int
	delay      time.Duration
	active     int
	maxActive  int
}

func (p *concurrentDoctorProber) LookPath(name string) (string, error) {
	return "/usr/bin/" + name, nil
}

func (p *concurrentDoctorProber) ProbeVersion(_ context.Context, bin string, _ time.Duration) (string, error) {
	p.mu.Lock()
	if p.probeCalls == nil {
		p.probeCalls = make(map[string]int)
	}
	p.probeCalls[bin]++
	p.active++
	if p.active > p.maxActive {
		p.maxActive = p.active
	}
	p.mu.Unlock()
	time.Sleep(p.delay)
	p.mu.Lock()
	p.active--
	p.mu.Unlock()
	return "version " + bin, nil
}

func TestDiagnoseRunnersConcurrentlyOrderingAndDedup(t *testing.T) {
	reg := worker.NewRegistry()
	reg.Register(binaryDoctorAdapter{name: "shared-a", bin: "shared"})
	reg.Register(binaryDoctorAdapter{name: "shared-b", bin: "shared"})
	reg.Register(binaryDoctorAdapter{name: "other", bin: "other"})
	prober := &concurrentDoctorProber{delay: 50 * time.Millisecond}
	names := []string{"shared-b", "other", "shared-a"}

	diags := diagnoseRunnersConcurrently(context.Background(), reg, names, true, time.Second, prober)

	if len(diags) != len(names) {
		t.Fatalf("expected %d diagnostics, got %d", len(names), len(diags))
	}
	for i, want := range names {
		if diags[i].Name != want {
			t.Fatalf("diagnostic[%d].Name = %q, want %q", i, diags[i].Name, want)
		}
		if diags[i].Status != DoctorOK || !diags[i].Available {
			t.Fatalf("unexpected diagnostic[%d]: %+v", i, diags[i])
		}
	}
	prober.mu.Lock()
	defer prober.mu.Unlock()
	if prober.probeCalls["/usr/bin/shared"] != 1 {
		t.Fatalf("expected shared binary probe once, got %d", prober.probeCalls["/usr/bin/shared"])
	}
	if prober.probeCalls["/usr/bin/other"] != 1 {
		t.Fatalf("expected other binary probe once, got %d", prober.probeCalls["/usr/bin/other"])
	}
	if prober.maxActive < 2 {
		t.Fatalf("expected concurrent probing, max active = %d", prober.maxActive)
	}
}

type stubRunnerProber struct {
	path       string
	lookErr    error
	version    string
	probeErr   error
	probeCalls int
}

func (p *stubRunnerProber) LookPath(name string) (string, error) {
	if p.lookErr != nil {
		return "", p.lookErr
	}
	if p.path != "" {
		return p.path, nil
	}
	return "/usr/bin/" + name, nil
}

func (p *stubRunnerProber) ProbeVersion(_ context.Context, _ string, _ time.Duration) (string, error) {
	p.probeCalls++
	return p.version, p.probeErr
}

type inProcessDoctorAdapter struct {
	name string
}

func (a inProcessDoctorAdapter) Name() string { return a.name }

func (a inProcessDoctorAdapter) Run(context.Context, worker.RunRequest) (worker.RunResult, error) {
	return worker.RunResult{}, nil
}

type binaryDoctorAdapter struct {
	name string
	bin  string
}

func (a binaryDoctorAdapter) Name() string { return a.name }

func (a binaryDoctorAdapter) Run(context.Context, worker.RunRequest) (worker.RunResult, error) {
	return worker.RunResult{}, nil
}

func (a binaryDoctorAdapter) BinaryName() string { return a.bin }

func doctorTestRegistry() *worker.Registry {
	reg := worker.NewRegistry()
	reg.Register(inProcessDoctorAdapter{name: "inproc"})
	reg.Register(binaryDoctorAdapter{name: "empty-bin", bin: "   "})
	reg.Register(binaryDoctorAdapter{name: "custom-bin", bin: "mybin"})
	return reg
}

func TestSelectDoctorRunners(t *testing.T) {
	reg := doctorTestRegistry()
	planWithRunner := &plan.Plan{
		Tasks: []plan.Task{{
			ID:     "T1",
			Wave:   1,
			Runner: "opencode",
		}},
	}

	tests := []struct {
		name string
		opts DoctorOptions
		p    *plan.Plan
		want []string
	}{
		{
			name: "all runners returns sorted registry names",
			opts: DoctorOptions{AllRunners: true},
			want: reg.Names(),
		},
		{
			name: "explicit runner is trimmed and lowercased",
			opts: DoctorOptions{Runner: "  Pi  "},
			want: []string{"pi"},
		},
		{
			name: "plan runners are collected when plan loaded",
			p:    planWithRunner,
			want: []string{"opencode"},
		},
		{
			name: "defaults to pi when no plan or runner",
			want: []string{"pi"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := selectDoctorRunners(tc.opts, tc.p, reg)
			if len(got) != len(tc.want) {
				t.Fatalf("selectDoctorRunners() = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("selectDoctorRunners() = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestDiagnoseRunner(t *testing.T) {
	tests := []struct {
		name             string
		runner           string
		probeVersion     bool
		prober           runnerProber
		direct           bool
		setup            func(t *testing.T)
		wantStatus       DoctorStatus
		wantAvailable    bool
		wantBinary       string
		wantPath         string
		wantPathNonEmpty bool
		wantVersion      string
		wantMsgSub       string
	}{
		{
			name:       "unknown adapter returns error",
			runner:     "ghost",
			prober:     &stubRunnerProber{},
			wantStatus: DoctorError,
			wantMsgSub: "unknown worker adapter",
		},
		{
			name:          "in-process adapter succeeds without binary",
			runner:        "inproc",
			prober:        &stubRunnerProber{},
			wantStatus:    DoctorOK,
			wantAvailable: true,
			wantMsgSub:    "in-process adapter (no external binary)",
		},
		{
			name:       "empty binary name returns error",
			runner:     "empty-bin",
			prober:     &stubRunnerProber{},
			wantStatus: DoctorError,
			wantMsgSub: "empty binary name",
		},
		{
			name:       "missing binary returns error",
			runner:     "custom-bin",
			prober:     &stubRunnerProber{lookErr: errors.New("not on path")},
			wantStatus: DoctorError,
			wantBinary: "mybin",
			wantMsgSub: `binary "mybin" not found in PATH`,
		},
		{
			name:          "version probe failure returns warning",
			runner:        "custom-bin",
			probeVersion:  true,
			prober:        &stubRunnerProber{path: "/usr/bin/mybin", probeErr: errors.New("exit 1")},
			wantStatus:    DoctorWarn,
			wantAvailable: true,
			wantBinary:    "mybin",
			wantPath:      "/usr/bin/mybin",
			wantMsgSub:    "probe failed",
		},
		{
			name:          "version probe success uses first line",
			runner:        "custom-bin",
			probeVersion:  true,
			prober:        &stubRunnerProber{path: "/usr/bin/mybin", version: "\n  mybin 1.2.3  \nextra\n"},
			wantStatus:    DoctorOK,
			wantAvailable: true,
			wantBinary:    "mybin",
			wantPath:      "/usr/bin/mybin",
			wantVersion:   "mybin 1.2.3",
			wantMsgSub:    "ready (/usr/bin/mybin, mybin 1.2.3)",
		},
		{
			name:          "version probe with empty output omits version",
			runner:        "custom-bin",
			probeVersion:  true,
			prober:        &stubRunnerProber{path: "/usr/bin/mybin", version: " \n\t\n"},
			wantStatus:    DoctorOK,
			wantAvailable: true,
			wantBinary:    "mybin",
			wantPath:      "/usr/bin/mybin",
			wantVersion:   "",
			wantMsgSub:    "ready (/usr/bin/mybin)",
		},
		{
			name:          "version probe disabled skips invocation",
			runner:        "custom-bin",
			prober:        &stubRunnerProber{path: "/usr/bin/mybin", version: "ignored", probeErr: errors.New("should not probe")},
			wantStatus:    DoctorOK,
			wantAvailable: true,
			wantBinary:    "mybin",
			wantPath:      "/usr/bin/mybin",
			wantMsgSub:    "found at /usr/bin/mybin",
		},
		{
			name:             "nil prober falls back to exec lookup",
			runner:           "fake-exec-bin",
			probeVersion:     true,
			prober:           nil,
			setup:            setupFakeDoctorBinary(t, "fake-exec-bin"),
			wantStatus:       DoctorOK,
			wantAvailable:    true,
			wantBinary:       "fake-exec-bin",
			wantPathNonEmpty: true,
			wantVersion:      "fake-exec 9.9.9",
			wantMsgSub:       "ready (",
		},
		{
			name:             "direct diagnoseRunner wrapper uses exec prober",
			runner:           "fake-exec-bin",
			probeVersion:     true,
			direct:           true,
			setup:            setupFakeDoctorBinary(t, "fake-exec-bin"),
			wantStatus:       DoctorOK,
			wantAvailable:    true,
			wantBinary:       "fake-exec-bin",
			wantPathNonEmpty: true,
			wantVersion:      "fake-exec 9.9.9",
			wantMsgSub:       "ready (",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup(t)
			}
			reg := doctorTestRegistry()
			reg.Register(binaryDoctorAdapter{name: "fake-exec-bin", bin: "fake-exec-bin"})

			var diag RunnerDiagnostic
			if tc.direct {
				diag = diagnoseRunner(context.Background(), reg, tc.runner, tc.probeVersion, 10*time.Second)
			} else {
				diag = diagnoseRunnerWithProber(context.Background(), reg, tc.runner, tc.probeVersion, 10*time.Second, tc.prober)
			}

			if diag.Status != tc.wantStatus {
				t.Fatalf("Status = %q, want %q (message=%s)", diag.Status, tc.wantStatus, diag.Message)
			}
			if diag.Available != tc.wantAvailable {
				t.Fatalf("Available = %v, want %v", diag.Available, tc.wantAvailable)
			}
			if diag.Binary != tc.wantBinary {
				t.Fatalf("Binary = %q, want %q", diag.Binary, tc.wantBinary)
			}
			if tc.wantPath != "" && diag.Path != tc.wantPath {
				t.Fatalf("Path = %q, want %q", diag.Path, tc.wantPath)
			}
			if tc.wantPathNonEmpty && diag.Path == "" {
				t.Fatalf("expected non-empty resolved path")
			}
			if diag.Version != tc.wantVersion {
				t.Fatalf("Version = %q, want %q", diag.Version, tc.wantVersion)
			}
			if tc.wantMsgSub != "" && !strings.Contains(diag.Message, tc.wantMsgSub) {
				t.Fatalf("Message = %q, want substring %q", diag.Message, tc.wantMsgSub)
			}
		})
	}
}

func setupFakeDoctorBinary(t *testing.T, name string) func(t *testing.T) {
	return func(t *testing.T) {
		t.Helper()
		binDir := t.TempDir()
		script := "#!/bin/sh\necho \"fake-exec 9.9.9\"\n"
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
}

func TestFirstLineSummary(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		maxLen int
		want   string
	}{
		{name: "empty string", input: "", maxLen: 10, want: ""},
		{name: "only whitespace lines", input: "   \n\t\n", maxLen: 10, want: ""},
		{name: "skips blank leading lines and trims", input: "\n  pi 1.0  \nsecond", maxLen: 20, want: "pi 1.0"},
		{name: "short line unchanged", input: "short", maxLen: 10, want: "short"},
		{name: "long line truncated", input: strings.Repeat("a", 15), maxLen: 10, want: strings.Repeat("a", 10) + "..."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := firstLineSummary(tc.input, tc.maxLen); got != tc.want {
				t.Fatalf("firstLineSummary(%q, %d) = %q, want %q", tc.input, tc.maxLen, got, tc.want)
			}
		})
	}
}

func findDoctorCheck(report DoctorReport, name string) *DoctorCheck {
	for i := range report.Checks {
		if report.Checks[i].Name == name {
			return &report.Checks[i]
		}
	}
	return nil
}

func TestRunDoctorScenarios(t *testing.T) {
	validPlan := func() *plan.Plan {
		return &plan.Plan{
			FeatureBranch: "feat/doctor",
			Tasks: []plan.Task{{
				ID:                 "T1",
				Wave:               1,
				Title:              "Task one",
				Status:             plan.StatusTodo,
				CommitMessage:      "feat: task one",
				WritableFiles:      []string{"a.go"},
				Requirements:       []string{"implement a"},
				AcceptanceCriteria: []string{"tests pass"},
				TargetedChecks:     []string{"go test ./..."},
			}},
		}
	}

	tests := []struct {
		name        string
		setup       func(t *testing.T) DoctorOptions
		wantHealthy bool
		verify      func(t *testing.T, report DoctorReport)
	}{
		{
			name: "not a git repository reports error",
			setup: func(t *testing.T) DoctorOptions {
				return DoctorOptions{RepoRoot: t.TempDir(), Runner: "pi", prober: &stubRunnerProber{path: "/usr/bin/pi", version: "pi 1.0"}}
			},
			wantHealthy: false,
			verify: func(t *testing.T, report DoctorReport) {
				if c := findDoctorCheck(report, "repository"); c == nil || c.Status != DoctorError {
					t.Fatalf("expected repository error check, got %+v", report.Checks)
				}
			},
		},
		{
			name: "dirty working tree reports warning",
			setup: func(t *testing.T) DoctorOptions {
				repo := initDoctorTestRepo(t, ".worktrees/\n")
				if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return DoctorOptions{RepoRoot: repo, Runner: "pi", prober: &stubRunnerProber{path: "/usr/bin/pi", version: "pi 1.0"}}
			},
			wantHealthy: true,
			verify: func(t *testing.T, report DoctorReport) {
				if c := findDoctorCheck(report, "working_tree"); c == nil || c.Status != DoctorWarn || !strings.Contains(c.Message, "dirty.txt") {
					t.Fatalf("expected dirty working_tree warning, got %+v", report.Checks)
				}
			},
		},
		{
			name: "stale worktree directory reports warning",
			setup: func(t *testing.T) DoctorOptions {
				repo := initDoctorTestRepo(t, ".worktrees/\n")
				if err := os.MkdirAll(filepath.Join(repo, ".worktrees", "T1"), 0o755); err != nil {
					t.Fatal(err)
				}
				return DoctorOptions{RepoRoot: repo, Runner: "pi", prober: &stubRunnerProber{path: "/usr/bin/pi", version: "pi 1.0"}}
			},
			wantHealthy: true,
			verify: func(t *testing.T, report DoctorReport) {
				if c := findDoctorCheck(report, "stale_worktrees"); c == nil || c.Status != DoctorWarn {
					t.Fatalf("expected stale_worktrees warning, got %+v", report.Checks)
				}
			},
		},
		{
			name: "invalid plan json reports plan error",
			setup: func(t *testing.T) DoctorOptions {
				repo := initDoctorTestRepo(t, ".worktrees/\n")
				if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repo, ".agents", "PLAN.json"), []byte("{invalid"), 0o644); err != nil {
					t.Fatal(err)
				}
				return DoctorOptions{RepoRoot: repo, PlanPath: ".agents/PLAN.json", Runner: "pi", prober: &stubRunnerProber{path: "/usr/bin/pi", version: "pi 1.0"}}
			},
			wantHealthy: false,
			verify: func(t *testing.T, report DoctorReport) {
				if c := findDoctorCheck(report, "plan_file"); c == nil || c.Status != DoctorError {
					t.Fatalf("expected plan_file error, got %+v", report.Checks)
				}
			},
		},
		{
			name: "plan with lint errors reports plan_lint error",
			setup: func(t *testing.T) DoctorOptions {
				repo := initDoctorTestRepo(t, ".worktrees/\n")
				p := validPlan()
				second := p.Tasks[0]
				second.ID = "T2"
				p.Tasks = append(p.Tasks, second)
				if err := plan.SavePlan(filepath.Join(repo, ".agents", "PLAN.json"), p); err != nil {
					t.Fatal(err)
				}
				return DoctorOptions{RepoRoot: repo, PlanPath: ".agents/PLAN.json", Runner: "pi", prober: &stubRunnerProber{path: "/usr/bin/pi", version: "pi 1.0"}}
			},
			wantHealthy: false,
			verify: func(t *testing.T, report DoctorReport) {
				if c := findDoctorCheck(report, "plan_lint"); c == nil || c.Status != DoctorError {
					t.Fatalf("expected plan_lint error, got %+v", report.Checks)
				}
			},
		},
		{
			name: "plan with lint warnings reports plan_lint warning",
			setup: func(t *testing.T) DoctorOptions {
				repo := initDoctorTestRepo(t, ".worktrees/\n")
				p := validPlan()
				p.Tasks[0].AcceptanceCriteria = nil
				if err := plan.SavePlan(filepath.Join(repo, ".agents", "PLAN.json"), p); err != nil {
					t.Fatal(err)
				}
				return DoctorOptions{RepoRoot: repo, PlanPath: ".agents/PLAN.json", Runner: "pi", prober: &stubRunnerProber{path: "/usr/bin/pi", version: "pi 1.0"}}
			},
			wantHealthy: true,
			verify: func(t *testing.T, report DoctorReport) {
				if c := findDoctorCheck(report, "plan_lint"); c == nil || c.Status != DoctorWarn {
					t.Fatalf("expected plan_lint warning, got %+v", report.Checks)
				}
			},
		},
		{
			name: "valid clean plan reports plan_lint ok",
			setup: func(t *testing.T) DoctorOptions {
				repo := initDoctorTestRepo(t, ".worktrees/\n")
				if err := plan.SavePlan(filepath.Join(repo, ".agents", "PLAN.json"), validPlan()); err != nil {
					t.Fatal(err)
				}
				return DoctorOptions{RepoRoot: repo, PlanPath: ".agents/PLAN.json", Runner: "pi", prober: &stubRunnerProber{path: "/usr/bin/pi", version: "pi 1.0"}}
			},
			wantHealthy: true,
			verify: func(t *testing.T, report DoctorReport) {
				if c := findDoctorCheck(report, "plan_lint"); c == nil || c.Status != DoctorOK {
					t.Fatalf("expected plan_lint ok, got %+v", report.Checks)
				}
			},
		},
		{
			name: "invalid orchestrator config reports registry error",
			setup: func(t *testing.T) DoctorOptions {
				repo := initDoctorTestRepo(t, ".worktrees/\n")
				if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repo, ".agents", "orchestrator.json"), []byte("{bad"), 0o644); err != nil {
					t.Fatal(err)
				}
				return DoctorOptions{RepoRoot: repo, Runner: "pi", prober: &stubRunnerProber{path: "/usr/bin/pi", version: "pi 1.0"}}
			},
			wantHealthy: false,
			verify: func(t *testing.T, report DoctorReport) {
				if c := findDoctorCheck(report, "runner_registry"); c == nil || c.Status != DoctorError {
					t.Fatalf("expected runner_registry error, got %+v", report.Checks)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.setup(t)
			report := RunDoctor(context.Background(), opts)
			if report.Healthy != tc.wantHealthy {
				t.Fatalf("Healthy = %v, want %v (errors=%d checks=%+v)", report.Healthy, tc.wantHealthy, report.Summary.Error, report.Checks)
			}
			if tc.verify != nil {
				tc.verify(t, report)
			}
		})
	}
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

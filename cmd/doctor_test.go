package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	report := RunDoctor(context.Background(), DoctorOptions{
		RepoRoot:     repo,
		AllRunners:   true,
		ProbeVersion: true,
	})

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

package gate

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/verifier"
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

func captureGateStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("create stdout pipe: %v", err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = orig
		_ = r.Close()
	}()

	fn()

	_ = w.Close()
	os.Stdout = orig
	out, readErr := io.ReadAll(r)
	if readErr != nil {
		t.Fatalf("read stdout: %v", readErr)
	}
	return string(out)
}

func TestGateLogWriterRouting(t *testing.T) {
	t.Setenv("TAKT_NO_CHECK_CACHE", "")

	t.Run("wave checks write logs to configured writer and not stdout", func(t *testing.T) {
		repo := initTestGitRepo(t)
		var logBuf bytes.Buffer
		waveTasks := []plan.Task{{ID: "T1"}, {ID: "T2"}}
		var runErr error
		stdout := captureGateStdout(t, func() {
			runErr = RunWaveChecksWithWriter(context.Background(), repo, 1, []string{"echo gatewave"}, waveTasks, []string{"a.go", "b.go"}, &logBuf)
		})
		if runErr != nil {
			t.Fatalf("RunWaveChecksWithWriter failed: %v", runErr)
		}
		if stdout != "" {
			t.Fatalf("expected no gate logs on stdout, got %q", stdout)
		}
		for _, want := range []string{"==> Running wave_checks (wave 1)", "  $ echo gatewave"} {
			if !strings.Contains(logBuf.String(), want) {
				t.Fatalf("expected %q in configured log writer, got %q", want, logBuf.String())
			}
		}
	})

	t.Run("targeted cache logs write to configured writer and not stdout", func(t *testing.T) {
		repo := initTestGitRepo(t)
		task := plan.Task{ID: "T1", TargetedChecks: []string{"echo targeted"}}
		var firstBuf bytes.Buffer
		var secondBuf bytes.Buffer
		var firstErr, secondErr error
		stdout := captureGateStdout(t, func() {
			firstErr = RunTargetedChecksWithWriter(context.Background(), repo, task, &firstBuf)
			secondErr = RunTargetedChecksWithWriter(context.Background(), repo, task, &secondBuf)
		})
		if firstErr != nil {
			t.Fatalf("first RunTargetedChecksWithWriter failed: %v", firstErr)
		}
		if secondErr != nil {
			t.Fatalf("second RunTargetedChecksWithWriter failed: %v", secondErr)
		}
		if stdout != "" {
			t.Fatalf("expected no targeted check logs on stdout, got %q", stdout)
		}
		if firstBuf.Len() != 0 {
			t.Fatalf("expected no cache log on first run, got %q", firstBuf.String())
		}
		if !strings.Contains(secondBuf.String(), "[CACHE] targeted_check") {
			t.Fatalf("expected targeted cache log in writer, got %q", secondBuf.String())
		}
	})

	t.Run("default nil writer preserves stdout behavior", func(t *testing.T) {
		repo := initTestGitRepo(t)
		waveTasks := []plan.Task{{ID: "T1"}, {ID: "T2"}}
		var runErr error
		stdout := captureGateStdout(t, func() {
			runErr = RunWaveChecks(context.Background(), repo, 1, []string{"echo defaultwave"}, waveTasks, []string{"a.go", "b.go"})
		})
		if runErr != nil {
			t.Fatalf("RunWaveChecks failed: %v", runErr)
		}
		if !strings.Contains(stdout, "==> Running wave_checks (wave 1)") {
			t.Fatalf("expected default wave check log on stdout, got %q", stdout)
		}
	})
}

func TestShouldSkipWaveChecks(t *testing.T) {
	checks := []string{"go vet ./...", "go test ./..."}

	if skip, _ := ShouldSkipWaveChecks(checks, []plan.Task{{ID: "T1"}, {ID: "T2"}}, []string{"README.md", "docs/notes.json"}); !skip {
		t.Fatalf("expected skip when all modified files are non-code")
	}

	if skip, _ := ShouldSkipWaveChecks(checks, []plan.Task{{ID: "T1", TargetedChecks: []string{"go vet ./...", "go test ./..."}}}, []string{"main.go"}); !skip {
		t.Fatalf("expected skip when single-task wave already ran identical targeted_checks")
	}

	if skip, _ := ShouldSkipWaveChecks(checks, []plan.Task{
		{ID: "T1", TargetedChecks: []string{"go vet ./...", "go test ./..."}},
		{ID: "T2", TargetedChecks: []string{"go vet ./...", "go test ./..."}},
	}, []string{"a.go", "b.go"}); skip {
		t.Fatalf("expected NOT to skip wave_checks when multiple code tasks integrated in wave")
	}

	if skip, _ := ShouldSkipWaveChecks(checks, []plan.Task{{ID: "T1", TargetedChecks: []string{"go vet ./..."}}}, []string{"main.go"}); skip {
		t.Fatalf("expected NOT to skip wave_checks when not all commands are covered")
	}
}

func TestRunShellCommandProcessGroupKill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := RunShellCommand(ctx, t.TempDir(), "sleep 30 & wait", nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected context cancellation error, got nil")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("expected prompt process-group termination, took %v", elapsed)
	}
}

func TestVerifyGoDiffSemanticsAndCrossStackSafety(t *testing.T) {
	goRepo := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(goRepo, "go.mod"), []byte("module example.com/demo\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goRepo, "app.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goRepo, "app_test.go"), []byte("package main\n\nimport \"testing\"\n\nfunc TestApp(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, goRepo, "add", "go.mod", "app.go", "app_test.go")
	runTestGit(t, goRepo, "commit", "-m", "init go repo")

	if err := os.WriteFile(filepath.Join(goRepo, "app.go"), []byte("package main\n\nfunc main() {\n\tdeadHelper()\n}\n\nfunc deadHelper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := plan.Task{ID: "T1", WritableFiles: []string{"app.go", "app_test.go"}}
	err := VerifyGoDiffSemantics(goRepo, task, []string{"app.go"}, map[string]bool{})
	if err == nil || !strings.Contains(err.Error(), "require new or updated *_test.go tests") {
		t.Fatalf("expected missing test error, got %v", err)
	}

	if err := os.WriteFile(filepath.Join(goRepo, "app.go"), []byte("package main\n\nfunc main() {}\n\nfunc orphanHelper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goRepo, "app_test.go"), []byte("package main\n\nimport \"testing\"\n\nfunc TestApp(t *testing.T) { _ = 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = VerifyGoDiffSemantics(goRepo, task, []string{"app.go", "app_test.go"}, map[string]bool{})
	if err == nil || !strings.Contains(err.Error(), "unreferenced newly added Go symbol(s)") {
		t.Fatalf("expected unreferenced symbol error, got %v", err)
	}

	if err := os.WriteFile(filepath.Join(goRepo, "app.go"), []byte("package main\n\nfunc main() { usedHelper() }\n\nfunc usedHelper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyGoDiffSemantics(goRepo, task, []string{"app.go", "app_test.go"}, map[string]bool{}); err != nil {
		t.Fatalf("expected valid Go diff to pass, got %v", err)
	}

	taskNonTest := plan.Task{ID: "T1", WritableFiles: []string{"app.go", "app_test.go"}, NonTestable: true}
	if err := VerifyGoDiffSemantics(goRepo, taskNonTest, []string{"app.go"}, map[string]bool{}); err != nil {
		t.Fatalf("expected NonTestable task to pass, got %v", err)
	}

	nodeRepo := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(nodeRepo, "package.json"), []byte(`{"name":"demo"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeRepo, "index.ts"), []byte("export const x = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyGoDiffSemantics(nodeRepo, plan.Task{ID: "N1", WritableFiles: []string{"index.ts"}}, []string{"index.ts"}, map[string]bool{}); err != nil {
		t.Fatalf("expected non-Go repo to be skipped cleanly, got %v", err)
	}
}

func TestTargetedCheckNoTestsAndCrossModelAudit(t *testing.T) {
	goRepo := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(goRepo, "go.mod"), []byte("module example.com/gate\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goRepo, "lib.go"), []byte("package gate\n\nfunc Sum(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goRepo, "lib_test.go"), []byte("package gate\n\nimport \"testing\"\n\nfunc TestSum(t *testing.T) { if Sum(1,2)!=3 { t.Fatal() } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, goRepo, "add", "go.mod", "lib.go", "lib_test.go")
	runTestGit(t, goRepo, "commit", "-m", "init")

	if err := os.WriteFile(filepath.Join(goRepo, "lib_test.go"), []byte("package gate\n\nimport \"testing\"\n\nfunc TestSum(t *testing.T) { if Sum(2,2)!=4 { t.Fatal() } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := plan.Task{
		ID:             "T1",
		WritableFiles:  []string{"lib_test.go"},
		TargetedChecks: []string{"go test -run TestNonExistent ./..."},
	}
	_, err := RunDeterministicGate(context.Background(), goRepo, task, "")
	if err == nil || !strings.Contains(err.Error(), "[no tests to run]") {
		t.Fatalf("expected [no tests to run] failure, got %v", err)
	}

	origAudit := verifier.RunAuditCommand
	defer func() { verifier.RunAuditCommand = origAudit }()

	task.TargetedChecks = []string{"go test ./..."}
	verifier.RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
		return "AUDIT: FAIL: missing edge case", nil
	}
	_, err = RunDeterministicGate(context.Background(), goRepo, task, "mock-auditor")
	if err == nil || !strings.Contains(err.Error(), "rejected diff") {
		t.Fatalf("expected cross-model auditor rejection, got %v", err)
	}

	verifier.RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
		return "AUDIT: PASS", nil
	}
	if _, err := RunDeterministicGate(context.Background(), goRepo, task, "mock-auditor"); err != nil {
		t.Fatalf("expected gate + auditor PASS, got %v", err)
	}
}

func TestRunTargetedChecksConcurrentExecution(t *testing.T) {
	wtDir := t.TempDir()
	syncDir := t.TempDir()

	barrier := func(self, peer string) string {
		selfFile := filepath.Join(syncDir, self)
		peerFile := filepath.Join(syncDir, peer)
		return "touch '" + selfFile + "' && i=0; while [ ! -f '" + peerFile + "' ] && [ $i -lt 200 ]; do sleep 0.01; i=$((i+1)); done; test -f '" + peerFile + "'"
	}

	task := plan.Task{
		ID:             "T-CONC",
		TargetedChecks: []string{barrier("c1", "c2"), barrier("c2", "c1")},
	}
	if err := runTargetedChecks(context.Background(), wtDir, task); err != nil {
		t.Fatalf("expected concurrent targeted_checks to pass barrier, got %v", err)
	}
}

func TestRunTargetedChecksCancelsOnFirstError(t *testing.T) {
	wtDir := t.TempDir()
	task := plan.Task{
		ID:             "T-CANCEL",
		TargetedChecks: []string{"echo boom && exit 1", "sleep 5"},
	}
	start := time.Now()
	err := runTargetedChecks(context.Background(), wtDir, task)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected boom failure, got %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected sibling check to be cancelled quickly, took %s", elapsed)
	}
}

func TestRunWaveChecksConcurrentFastCancel(t *testing.T) {
	repoRoot := t.TempDir()
	syncDir := t.TempDir()

	barrier := func(self, peer string) string {
		selfFile := filepath.Join(syncDir, self)
		peerFile := filepath.Join(syncDir, peer)
		return "touch '" + selfFile + "' && i=0; while [ ! -f '" + peerFile + "' ] && [ $i -lt 200 ]; do sleep 0.01; i=$((i+1)); done; test -f '" + peerFile + "'"
	}

	waveTasks := []plan.Task{{ID: "T-1", NonTestable: false}}
	if err := RunWaveChecks(context.Background(), repoRoot, 1, []string{barrier("w1", "w2"), barrier("w2", "w1")}, waveTasks, []string{"main.go"}); err != nil {
		t.Fatalf("expected concurrent wave_checks to pass barrier, got %v", err)
	}

	start := time.Now()
	err := RunWaveChecks(context.Background(), repoRoot, 2, []string{"echo waveboom && exit 1", "sleep 5"}, waveTasks, []string{"main.go"})
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "waveboom") {
		t.Fatalf("expected waveboom failure, got %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected sibling wave check to be cancelled quickly, took %s", elapsed)
	}
}

func TestVerifyGoDiffSemanticsTrackedAndUntrackedSymbols(t *testing.T) {
	repo := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/test\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	runTestGit(t, repo, "add", "go.mod", "main.go")
	runTestGit(t, repo, "commit", "-m", "chore: add go module")

	// Add an untracked Go file with a referenced helper and a tracked modification calling it.
	if err := os.WriteFile(filepath.Join(repo, "helper.go"), []byte("package main\n\nfunc usedHelper() int { return 42 }\n"), 0o644); err != nil {
		t.Fatalf("write helper.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { _ = usedHelper() }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	task := plan.Task{ID: "T-SEM", NonTestable: true}
	if err := VerifyGoDiffSemantics(repo, task, []string{"main.go", "helper.go"}, nil); err != nil {
		t.Fatalf("expected referenced helper across tracked+untracked files to pass, got %v", err)
	}

	// Add an unreferenced function in helper.go; VerifyGoDiffSemantics should reject it.
	if err := os.WriteFile(filepath.Join(repo, "helper.go"), []byte("package main\n\nfunc usedHelper() int { return 42 }\nfunc orphanHelper() int { return 0 }\n"), 0o644); err != nil {
		t.Fatalf("rewrite helper.go: %v", err)
	}
	err := VerifyGoDiffSemantics(repo, task, []string{"main.go", "helper.go"}, nil)
	if err == nil || !strings.Contains(err.Error(), "orphanHelper") {
		t.Fatalf("expected unreferenced orphanHelper error, got %v", err)
	}
}

func TestRunWaveChecksContextCancellation(t *testing.T) {
	repoRoot := initTestGitRepo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	waveTasks := []plan.Task{{ID: "T-1", NonTestable: false}}
	start := time.Now()
	err := RunWaveChecks(ctx, repoRoot, 1, []string{"sleep 10"}, waveTasks, []string{"main.go"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected RunWaveChecks to fail when context is canceled")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected RunWaveChecks to cancel promptly, took %s", elapsed)
	}
}

func TestValidateGoTestTargetedCheck(t *testing.T) {
	tests := []struct {
		name    string
		cmd     string
		wantErr bool
	}{
		{name: "non go test command", cmd: "npm test", wantErr: false},
		{name: "valid go test", cmd: "go test -race ./internal/gate", wantErr: false},
		{name: "valid go test with run", cmd: "go test -run TestFoo ./...", wantErr: false},
		{name: "dummy empty caret dollar", cmd: "go test -run ^$ ./...", wantErr: true},
		{name: "dummy quoted caret dollar", cmd: "go test -run '^$' ./...", wantErr: true},
		{name: "dummy TestNothing", cmd: "go test -run TestNothing ./...", wantErr: true},
		{name: "dummy NONE", cmd: "go test -run NONE ./...", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateGoTestTargetedCheck(tc.cmd)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateGoTestTargetedCheck(%q) err=%v, wantErr=%v", tc.cmd, err, tc.wantErr)
			}
		})
	}
}

func TestValidateShellSyntax(t *testing.T) {
	tests := []struct {
		name    string
		cmd     string
		wantErr bool
	}{
		{name: "empty command", cmd: "   ", wantErr: true},
		{name: "valid pipeline", cmd: "go vet ./... && go test ./...", wantErr: false},
		{name: "unclosed quote", cmd: "echo 'unclosed", wantErr: true},
		{name: "unclosed subshell", cmd: "if true; then echo hi", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateShellSyntax(tc.cmd)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateShellSyntax(%q) err=%v, wantErr=%v", tc.cmd, err, tc.wantErr)
			}
		})
	}
}

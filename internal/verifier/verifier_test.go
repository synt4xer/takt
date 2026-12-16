package verifier

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/synt4xer/takt/internal/worker"
)

func TestParseVerdict(t *testing.T) {
	v, err := ParseVerdict("```json\n{\"verdict\":\"pass\",\"reason\":\"looks good\"}\n```")
	if err != nil {
		t.Fatalf("ParseVerdict failed: %v", err)
	}
	if v.Verdict != "PASS" || v.Reason != "looks good" {
		t.Fatalf("unexpected verdict: %+v", v)
	}

	if _, err := ParseVerdict(""); err == nil {
		t.Fatal("expected error for empty input")
	}
	if _, err := ParseVerdict("plain text without json"); err == nil {
		t.Fatal("expected error when no JSON object exists")
	}
}

func TestRunCrossModelAudit(t *testing.T) {
	orig := RunAuditCommand
	defer func() { RunAuditCommand = orig }()

	RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
		return "AUDIT: PASS", nil
	}
	if err := RunCrossModelAudit(context.Background(), t.TempDir(), "mock", []string{"req"}, []string{"ac"}); err != nil {
		t.Fatalf("expected PASS, got %v", err)
	}

	RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
		return "AUDIT: FAIL: missing test", nil
	}
	err := RunCrossModelAudit(context.Background(), t.TempDir(), "mock", []string{"req"}, []string{"ac"})
	if err == nil || !strings.Contains(err.Error(), "rejected diff") {
		t.Fatalf("expected rejection error, got %v", err)
	}
}

func TestRunCrossModelAuditIncludesUntrackedAndRejectsOversizedDiff(t *testing.T) {
	orig := RunAuditCommand
	defer func() { RunAuditCommand = orig }()

	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")

	// Add an untracked file and verify its content appears in the audit prompt.
	if err := os.WriteFile(filepath.Join(repo, "new_feature.go"), []byte("package main\nfunc Hello() string { return \"hi\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var capturedPrompt string
	RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
		capturedPrompt = prompt
		return "AUDIT: PASS", nil
	}
	if err := RunCrossModelAudit(context.Background(), repo, "mock", []string{"add Hello"}, []string{"returns hi"}); err != nil {
		t.Fatalf("expected PASS for untracked file, got %v", err)
	}
	if !strings.Contains(capturedPrompt, "new_feature.go") || !strings.Contains(capturedPrompt, "func Hello()") {
		t.Fatalf("expected audit prompt to include untracked file diff, got:\n%s", capturedPrompt)
	}

	// Oversized diff (>24 KB) must return INCONCLUSIVE without calling auditor.
	bigContent := strings.Repeat("x", 26*1024) + "\n"
	if err := os.WriteFile(filepath.Join(repo, "big.txt"), []byte(bigContent), 0o644); err != nil {
		t.Fatal(err)
	}
	called := false
	RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
		called = true
		return "AUDIT: PASS", nil
	}
	err := RunCrossModelAudit(context.Background(), repo, "mock", []string{"req"}, []string{"ac"})
	if err == nil || !strings.Contains(err.Error(), "INCONCLUSIVE") {
		t.Fatalf("expected INCONCLUSIVE error for oversized diff, got %v", err)
	}
	if called {
		t.Fatal("expected oversized diff to short-circuit before invoking auditor")
	}
}

type stubAuditAdapter struct {
	name string
	fn   func(context.Context, worker.RunRequest) (worker.RunResult, error)
}

func (a *stubAuditAdapter) Name() string { return a.name }

func (a *stubAuditAdapter) Run(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
	return a.fn(ctx, req)
}

func TestRunCrossModelAuditWithRunnerRoutesThroughRegistry(t *testing.T) {
	orig := RunAuditCommand
	defer func() { RunAuditCommand = orig }()
	RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
		t.Fatal("RunAuditCommand should not be called when a registry adapter handles the audit runner")
		return "", nil
	}

	for _, runnerName := range []string{"pi", "custom-auditor"} {
		t.Run(runnerName, func(t *testing.T) {
			reg := worker.NewRegistry()
			var gotReq worker.RunRequest
			reg.Register(&stubAuditAdapter{
				name: runnerName,
				fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
					gotReq = req
					return worker.RunResult{AssistantText: "AUDIT: PASS"}, nil
				},
			})

			if err := RunCrossModelAuditWithRunner(context.Background(), reg, runnerName, t.TempDir(), "auditor-model", []string{"req-1"}, []string{"ac-1"}); err != nil {
				t.Fatalf("expected PASS through registry adapter %q, got %v", runnerName, err)
			}
			if !gotReq.AuditMode || gotReq.Model != "auditor-model" {
				t.Fatalf("unexpected audit request: %+v", gotReq)
			}
			if !strings.Contains(gotReq.Prompt, "req-1") || !strings.Contains(gotReq.Prompt, "ac-1") {
				t.Fatalf("expected audit prompt to include requirements and criteria: %s", gotReq.Prompt)
			}
		})
	}
}

func TestBuildAuditDiffContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := buildAuditDiff(ctx, t.TempDir()); got != "" {
		t.Fatalf("expected empty diff on canceled context, got %q", got)
	}
}

func TestDefaultRunAuditCommand(t *testing.T) {
	wtDir := t.TempDir()
	binDir := t.TempDir()
	argsPath := filepath.Join(wtDir, "pi-args.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsPath + "\necho 'AUDIT: PASS'\n"
	if err := os.WriteFile(filepath.Join(binDir, "pi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	out, err := DefaultRunAuditCommand(context.Background(), wtDir, "test-model", "audit prompt")
	if err != nil {
		t.Fatalf("DefaultRunAuditCommand failed: %v (out=%q)", err, out)
	}
	if !strings.Contains(out, "AUDIT: PASS") {
		t.Fatalf("expected AUDIT: PASS output, got %q", out)
	}
	argsRaw, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatalf("read recorded args: %v", err)
	}
	argsText := string(argsRaw)
	for _, want := range []string{"-p", "--no-session", "--no-tools", "--model", "test-model", "audit prompt"} {
		if !strings.Contains(argsText, want) {
			t.Fatalf("expected arg %q in pi invocation, got:\n%s", want, argsText)
		}
	}
}

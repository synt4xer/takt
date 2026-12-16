package verifier

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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

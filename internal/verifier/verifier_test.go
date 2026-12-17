package verifier

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestRunCrossModelAuditPassVerdicts(t *testing.T) {
	orig := RunAuditCommand
	defer func() { RunAuditCommand = orig }()

	passOutputs := []string{
		"AUDIT: PASS",
		"```\nAUDIT: PASS\n```",
		"audit: pass",
		`{"verdict":"PASS","reason":"all good"}`,
		"```json\n{\"verdict\":\"pass\",\"reason\":\"all good\"}\n```",
	}
	for _, out := range passOutputs {
		RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
			return out, nil
		}
		if err := RunCrossModelAudit(context.Background(), t.TempDir(), "mock", []string{"req"}, []string{"ac"}); err != nil {
			t.Fatalf("expected PASS for output %q, got %v", out, err)
		}
	}
}

func TestRunCrossModelAuditFailsClosed(t *testing.T) {
	orig := RunAuditCommand
	defer func() { RunAuditCommand = orig }()

	failOutputs := []string{
		"",
		"   \n\t",
		"I cannot assist with that request.",
		"seems fine to me",
		`{"verdict":"PA`,
		`{"verdict":`,
		`{"verdict":"MAYBE"}`,
		`{"verdict":"FAIL","reason":"missing tests"}`,
		`{"verdict":"INCONCLUSIVE"}`,
		"AUDIT: FAIL: missing tests",
		"AUDIT: INCONCLUSIVE",
		"AUDIT: PASSES",
		"NOT AUDIT: PASS",
	}
	for _, out := range failOutputs {
		RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
			return out, nil
		}
		if err := RunCrossModelAudit(context.Background(), t.TempDir(), "mock", []string{"req"}, []string{"ac"}); err == nil {
			t.Fatalf("expected fail-closed error for output %q", out)
		}
	}
}

func TestRunCrossModelAuditIncludesUntrackedAndPrioritizesCodeOverLargeGenerated(t *testing.T) {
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

	// Large generated/lock file sorts before the code file and exceeds the audit
	// cap on its own. Code diffs must still fit and be audited.
	if err := os.MkdirAll(filepath.Join(repo, "aaa"), 0o755); err != nil {
		t.Fatal(err)
	}
	bigGenerated := strings.Repeat("x", 26*1024) + "\n"
	if err := os.WriteFile(filepath.Join(repo, "aaa", "package-lock.json"), []byte(bigGenerated), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "zz_feature.go"), []byte("package main\nfunc Hello() string { return \"hi\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var capturedPrompt string
	RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
		capturedPrompt = prompt
		return "AUDIT: PASS", nil
	}
	if err := RunCrossModelAudit(context.Background(), repo, "mock", []string{"add Hello"}, []string{"returns hi"}); err != nil {
		t.Fatalf("expected PASS when code diff fits, got %v", err)
	}
	if !strings.Contains(capturedPrompt, "zz_feature.go") || !strings.Contains(capturedPrompt, "func Hello()") {
		t.Fatalf("expected audit prompt to include untracked code diff, got:\n%s", capturedPrompt)
	}
	diff := buildAuditDiff(context.Background(), repo)
	if len(diff) > maxAuditDiffBytes {
		t.Fatalf("expected bounded audit diff <= %d bytes, got %d", maxAuditDiffBytes, len(diff))
	}
	if !strings.Contains(diff, "func Hello()") {
		t.Fatalf("expected code diff to be prioritized into bounded diff, got:\n%s", diff)
	}
	if strings.Contains(diff, bigGenerated) {
		t.Fatal("expected generated file content to be truncated at the audit diff cap")
	}

	// A code diff that itself exceeds the cap must return INCONCLUSIVE without calling auditor.
	if err := os.Remove(filepath.Join(repo, "aaa", "package-lock.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "huge_code.go"), []byte("package main\n"+strings.Repeat("x", 26*1024)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	called := false
	RunAuditCommand = func(ctx context.Context, wtDir, model, prompt string) (string, error) {
		called = true
		return "AUDIT: PASS", nil
	}
	err := RunCrossModelAudit(context.Background(), repo, "mock", []string{"req"}, []string{"ac"})
	if err == nil || !strings.Contains(err.Error(), "INCONCLUSIVE") {
		t.Fatalf("expected INCONCLUSIVE error for oversized code diff, got %v", err)
	}
	if called {
		t.Fatal("expected oversized code diff to short-circuit before invoking auditor")
	}
	if diff := buildAuditDiff(context.Background(), repo); len(diff) > maxAuditDiffBytes {
		t.Fatalf("expected capped diff, got %d bytes", len(diff))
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

func TestRunCrossModelAuditWithRunnerSecuresRunRequest(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "super-secret-gh")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "super-secret-aws")
	t.Setenv("TAKT_AUDIT_SECRET", "super-secret-takt")

	reg := worker.NewRegistry()
	var gotReq worker.RunRequest
	reg.Register(&stubAuditAdapter{
		name: "auditor",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			gotReq = req
			return worker.RunResult{AssistantText: "AUDIT: PASS"}, nil
		},
	})

	if err := RunCrossModelAuditWithRunner(context.Background(), reg, "auditor", t.TempDir(), "auditor-model", []string{"req"}, []string{"ac"}); err != nil {
		t.Fatalf("unexpected audit error: %v", err)
	}
	if !gotReq.Sandbox {
		t.Fatal("expected auditor RunRequest.Sandbox to be true")
	}
	if gotReq.Timeout <= 0 || gotReq.Timeout > defaultAuditTimeout {
		t.Fatalf("expected bounded non-zero audit timeout <= %s, got %s", defaultAuditTimeout, gotReq.Timeout)
	}
	for _, entry := range gotReq.Env {
		if strings.Contains(entry, "super-secret") || strings.Contains(strings.ToUpper(entry), "GITHUB_TOKEN") || strings.Contains(strings.ToUpper(entry), "AWS_") {
			t.Fatalf("expected sanitized audit env without host secrets, got %q", entry)
		}
	}
}

func TestRunCrossModelAuditWithOptions(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "super-secret-gh")
	reg := worker.NewRegistry()
	var gotReq worker.RunRequest
	reg.Register(&stubAuditAdapter{
		name: "auditor",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			gotReq = req
			return worker.RunResult{AssistantText: "AUDIT: PASS"}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	limiter := worker.NewRateLimiter(1)
	opts := AuditOptions{
		RateLimiter:      limiter,
		Sandbox:          true,
		ExcludeRules:     []string{"rule-a"},
		ForceInlineRules: []string{"rule-b"},
		Timeout:          30 * time.Second,
	}
	if err := RunCrossModelAuditWithOptions(ctx, reg, "auditor", t.TempDir(), "auditor-model", []string{"req"}, []string{"ac"}, opts); err != nil {
		t.Fatalf("unexpected audit error: %v", err)
	}
	if !gotReq.Sandbox {
		t.Fatal("expected Sandbox to be enabled")
	}
	if gotReq.Timeout <= 0 || gotReq.Timeout > 5*time.Second {
		t.Fatalf("expected timeout bounded by parent context deadline, got %s", gotReq.Timeout)
	}
	envJoined := strings.Join(gotReq.Env, "\n")
	if !strings.Contains(envJoined, "AGY_RULES_EXCLUDE=rule-a") || !strings.Contains(envJoined, "AGY_RULES_FORCE_INLINE=rule-b") {
		t.Fatalf("expected rule env entries in audit request, got %q", gotReq.Env)
	}
	if strings.Contains(envJoined, "super-secret") || strings.Contains(strings.ToUpper(envJoined), "GITHUB_TOKEN") {
		t.Fatalf("expected sanitized audit env, got %q", gotReq.Env)
	}

	slotCtx, slotCancel := context.WithTimeout(context.Background(), time.Second)
	defer slotCancel()
	if err := limiter.AcquireSlotForRunnerContext(slotCtx, "auditor"); err != nil {
		t.Fatalf("expected rate limiter slot to be released after audit: %v", err)
	}
	limiter.ReleaseSlotForRunner("auditor")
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

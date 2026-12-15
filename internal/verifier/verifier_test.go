package verifier

import (
	"context"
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

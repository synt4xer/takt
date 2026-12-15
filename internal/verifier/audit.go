package verifier

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/synt4xer/takt/internal/vcs"
)

// RunAuditCommand executes the cross-model audit CLI. Exposed as a var for testing.
var RunAuditCommand = DefaultRunAuditCommand

// DefaultRunAuditCommand invokes `pi` in read-only no-tools mode for diff auditing.
func DefaultRunAuditCommand(ctx context.Context, wtDir, model, prompt string) (string, error) {
	cmd := exec.CommandContext(ctx, "pi", "-p", "--no-session", "--no-tools", "--model", model, prompt)
	cmd.Dir = wtDir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// RunCrossModelAudit runs a read-only cross-model diff audit against requirements and acceptance criteria.
func RunCrossModelAudit(ctx context.Context, wtDir, auditorModel string, requirements, acceptanceCriteria []string) error {
	diffOut, _ := vcs.GitOutput(wtDir, "diff", "HEAD")
	if len(diffOut) > 24*1024 {
		diffOut = diffOut[:24*1024] + "\n... [truncated]"
	}
	var b strings.Builder
	b.WriteString("You are a strict read-only diff auditor. Verify whether the diff satisfies all requirements and acceptance criteria.\n")
	b.WriteString("Reply with `AUDIT: PASS` or `AUDIT: FAIL: <concise reason>`.\n\n")
	b.WriteString("## Requirements\n")
	for _, r := range requirements {
		b.WriteString("- " + r + "\n")
	}
	b.WriteString("\n## Acceptance Criteria\n")
	for _, ac := range acceptanceCriteria {
		b.WriteString("- " + ac + "\n")
	}
	b.WriteString("\n## Diff\n```diff\n" + diffOut + "\n```\n")

	out, err := RunAuditCommand(ctx, wtDir, auditorModel, b.String())
	if err != nil {
		return fmt.Errorf("cross-model auditor (%s) failed: %w\n%s", auditorModel, err, trimTailLines(out, 20))
	}
	if strings.Contains(out, "AUDIT: FAIL") {
		return fmt.Errorf("cross-model auditor (%s) rejected diff:\n%s", auditorModel, trimTailLines(out, 20))
	}
	return nil
}

func trimTailLines(s string, maxLines int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxLines <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n")
}

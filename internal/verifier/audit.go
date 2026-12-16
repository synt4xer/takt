package verifier

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/synt4xer/takt/internal/worker"
)

// RunAuditCommand executes the cross-model audit CLI. Exposed as a var for testing.
var RunAuditCommand = DefaultRunAuditCommand

// DefaultRunAuditCommand invokes `pi` in read-only no-tools mode via the worker registry.
func DefaultRunAuditCommand(ctx context.Context, wtDir, model, prompt string) (string, error) {
	adapter, err := worker.NewRegistry().Get("pi")
	if err != nil {
		return "", err
	}
	res, runErr := adapter.Run(ctx, worker.RunRequest{
		WorkDir:   wtDir,
		Model:     model,
		Prompt:    prompt,
		AuditMode: true,
	})
	if res.AssistantText != "" {
		return res.AssistantText, runErr
	}
	return res.RawOutput, runErr
}

// legacyAuditAdapter preserves the overridable RunAuditCommand hook while routing through the Registry.
type legacyAuditAdapter struct{}

func (legacyAuditAdapter) Name() string { return "pi" }

func (legacyAuditAdapter) Run(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
	out, err := RunAuditCommand(ctx, req.WorkDir, req.Model, req.Prompt)
	return worker.RunResult{AssistantText: out, RawOutput: out}, err
}

// RunCrossModelAudit runs a read-only cross-model diff audit against requirements and acceptance criteria.
func RunCrossModelAudit(ctx context.Context, wtDir, auditorModel string, requirements, acceptanceCriteria []string) error {
	return RunCrossModelAuditWithRunner(ctx, nil, "pi", wtDir, auditorModel, requirements, acceptanceCriteria)
}

const maxAuditDiffBytes = 24 * 1024

func gitOutputCtx(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	worker.ConfigureProcessGroup(cmd)
	out, err := cmd.Output()
	return string(out), err
}

func buildAuditDiff(ctx context.Context, wtDir string) string {
	if ctx.Err() != nil {
		return ""
	}
	diffOut, _ := gitOutputCtx(ctx, wtDir, "diff", "HEAD")
	untracked, err := gitOutputCtx(ctx, wtDir, "ls-files", "--others", "--exclude-standard")
	if err != nil || strings.TrimSpace(untracked) == "" {
		return diffOut
	}
	var b strings.Builder
	b.WriteString(diffOut)
	for _, line := range strings.Split(untracked, "\n") {
		if ctx.Err() != nil {
			break
		}
		f := strings.TrimSpace(line)
		if f == "" {
			continue
		}
		cmd := exec.CommandContext(ctx, "git", "diff", "--no-index", "--", "/dev/null", f)
		cmd.Dir = wtDir
		out, _ := cmd.Output()
		if len(out) > 0 {
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			b.Write(out)
		}
	}
	return b.String()
}

// RunCrossModelAuditWithRunner runs a read-only cross-model diff audit using the specified runner
// resolved from registry (or a default registry wrapping RunAuditCommand when registry is nil).
func RunCrossModelAuditWithRunner(ctx context.Context, registry *worker.Registry, runnerName, wtDir, auditorModel string, requirements, acceptanceCriteria []string) error {
	diffOut := buildAuditDiff(ctx, wtDir)
	if len(diffOut) > maxAuditDiffBytes {
		return fmt.Errorf("cross-model auditor (%s) AUDIT: INCONCLUSIVE: diff size (%d bytes) exceeds %d-byte audit limit", auditorModel, len(diffOut), maxAuditDiffBytes)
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

	if registry == nil {
		registry = worker.NewRegistry()
		registry.Register(legacyAuditAdapter{})
	}
	runner := strings.TrimSpace(runnerName)
	if runner == "" {
		runner = "pi"
	}
	adapter, getErr := registry.Get(runner)
	if getErr != nil {
		return fmt.Errorf("cross-model auditor (%s/%s): %w", runner, auditorModel, getErr)
	}
	res, err := adapter.Run(ctx, worker.RunRequest{
		WorkDir:   wtDir,
		Model:     auditorModel,
		Prompt:    b.String(),
		AuditMode: true,
	})
	out := res.AssistantText
	if out == "" {
		out = res.RawOutput
	}
	if err != nil {
		return fmt.Errorf("cross-model auditor (%s) failed: %w\n%s", auditorModel, err, trimTailLines(out, 20))
	}
	if strings.Contains(out, "AUDIT: FAIL") {
		return fmt.Errorf("cross-model auditor (%s) rejected diff:\n%s", auditorModel, trimTailLines(out, 20))
	}
	if strings.Contains(out, "AUDIT: INCONCLUSIVE") {
		return fmt.Errorf("cross-model auditor (%s) returned INCONCLUSIVE:\n%s", auditorModel, trimTailLines(out, 20))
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

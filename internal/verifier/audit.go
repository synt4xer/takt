package verifier

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"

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

const (
	maxAuditDiffBytes   = 24 * 1024
	defaultAuditTimeout = 2 * time.Minute
)

// AuditOptions configures cross-model audit execution.
type AuditOptions struct {
	RateLimiter      *worker.RateLimiter
	Sandbox          bool
	ExcludeRules     []string
	ForceInlineRules []string
	Timeout          time.Duration
}

func gitOutputCtx(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	worker.ConfigureProcessGroup(cmd)
	out, err := cmd.Output()
	return string(out), err
}

var auditGeneratedLockNames = map[string]bool{
	"go.sum":            true,
	"package-lock.json": true,
	"pnpm-lock.yaml":    true,
	"yarn.lock":         true,
	"cargo.lock":        true,
	"poetry.lock":       true,
	"uv.lock":           true,
	"composer.lock":     true,
	"gemfile.lock":      true,
	"flake.lock":        true,
	"bun.lockb":         true,
}

var auditCodeExtensions = map[string]bool{
	".go": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true,
	".mjs": true, ".cjs": true, ".py": true, ".rs": true, ".java": true,
	".kt": true, ".kts": true, ".rb": true, ".c": true, ".h": true,
	".cc": true, ".cpp": true, ".hpp": true, ".cs": true, ".swift": true,
	".php": true, ".scala": true, ".sh": true, ".bash": true, ".zsh": true,
	".sql": true, ".proto": true, ".graphql": true, ".vue": true, ".svelte": true,
	".dart": true, ".lua": true, ".r": true, ".m": true, ".mm": true,
	".ex": true, ".exs": true, ".erl": true, ".hs": true, ".clj": true,
	".fs": true, ".fsx": true, ".groovy": true, ".pl": true, ".pm": true,
	".asm": true, ".s": true, ".zig": true, ".nim": true, ".v": true,
}

type auditDiffEntry struct {
	path      string
	untracked bool
	priority  int
}

type boundedAuditDiffWriter struct {
	b        *strings.Builder
	limit    int
	overflow bool
}

var errAuditDiffLimit = errors.New("audit diff limit reached")

func (w *boundedAuditDiffWriter) Len() int   { return w.b.Len() }
func (w *boundedAuditDiffWriter) Full() bool { return w.b.Len() >= w.limit }

func (w *boundedAuditDiffWriter) Write(p []byte) (int, error) {
	remaining := w.limit - w.b.Len()
	if remaining <= 0 {
		if len(p) > 0 {
			w.overflow = true
		}
		return 0, errAuditDiffLimit
	}
	if len(p) > remaining {
		n, _ := w.b.Write(p[:remaining])
		w.overflow = true
		return n, errAuditDiffLimit
	}
	return w.b.Write(p)
}

func splitNULPaths(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\x00")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func auditGeneratedOrFixturePath(norm, base string) bool {
	for _, seg := range strings.Split(norm, "/") {
		switch seg {
		case "vendor", "node_modules", "testdata", "fixtures", "fixture", "__snapshots__",
			"snapshots", "golden", "generated", "dist", "build", "target", "coverage",
			".next", ".cache", "testfixtures", "mocks":
			return true
		}
	}
	if auditGeneratedLockNames[base] || strings.HasSuffix(base, ".lock") ||
		strings.HasSuffix(base, ".min.js") || strings.HasSuffix(base, ".min.css") ||
		strings.HasSuffix(base, ".map") || strings.HasSuffix(base, ".pb.go") ||
		strings.HasSuffix(base, ".gen.go") || strings.Contains(base, ".generated.") ||
		strings.HasPrefix(base, "zz_generated") {
		return true
	}
	return false
}

func auditFilePriority(filePath string) int {
	norm := strings.ToLower(strings.ReplaceAll(filePath, "\\", "/"))
	base := norm
	if i := strings.LastIndexByte(norm, '/'); i >= 0 {
		base = norm[i+1:]
	}
	if auditGeneratedOrFixturePath(norm, base) {
		return 2
	}
	if i := strings.LastIndexByte(base, '.'); i >= 0 && auditCodeExtensions[base[i:]] {
		return 0
	}
	return 1
}

func collectAuditDiffEntries(ctx context.Context, wtDir string) []auditDiffEntry {
	trackedRaw, _ := gitOutputCtx(ctx, wtDir, "diff", "--name-only", "-z", "HEAD")
	untrackedRaw, _ := gitOutputCtx(ctx, wtDir, "ls-files", "-z", "--others", "--exclude-standard")
	var entries []auditDiffEntry
	for _, p := range splitNULPaths(trackedRaw) {
		entries = append(entries, auditDiffEntry{path: p, priority: auditFilePriority(p)})
	}
	for _, p := range splitNULPaths(untrackedRaw) {
		entries = append(entries, auditDiffEntry{path: p, untracked: true, priority: auditFilePriority(p)})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].priority != entries[j].priority {
			return entries[i].priority < entries[j].priority
		}
		if entries[i].untracked != entries[j].untracked {
			return !entries[i].untracked
		}
		return entries[i].path < entries[j].path
	})
	return entries
}

func buildAuditDiffBounded(ctx context.Context, wtDir string) (string, bool) {
	if ctx.Err() != nil {
		return "", false
	}
	entries := collectAuditDiffEntries(ctx, wtDir)
	var sb strings.Builder
	bw := &boundedAuditDiffWriter{b: &sb, limit: maxAuditDiffBytes}
	codeTruncated := false
	for _, e := range entries {
		if ctx.Err() != nil {
			break
		}
		if bw.Full() {
			if e.priority == 0 {
				codeTruncated = true
			}
			break
		}
		if sb.Len() > 0 {
			_, _ = bw.Write([]byte("\n"))
			if bw.overflow {
				if e.priority == 0 {
					codeTruncated = true
				}
				break
			}
		}
		var args []string
		if e.untracked {
			args = []string{"diff", "--no-index", "--", "/dev/null", e.path}
		} else {
			args = []string{"diff", "HEAD", "--", e.path}
		}
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = wtDir
		worker.ConfigureProcessGroup(cmd)
		cmd.Stdout = bw
		beforeOverflow := bw.overflow
		_ = cmd.Run()
		if bw.overflow && !beforeOverflow {
			if e.priority == 0 {
				codeTruncated = true
			}
			break
		}
	}
	return sb.String(), codeTruncated
}

func buildAuditDiff(ctx context.Context, wtDir string) string {
	diff, _ := buildAuditDiffBounded(ctx, wtDir)
	return diff
}

// RunCrossModelAuditWithRunner runs a read-only cross-model diff audit using the specified runner
// resolved from registry (or a default registry wrapping RunAuditCommand when registry is nil).
func RunCrossModelAuditWithRunner(ctx context.Context, registry *worker.Registry, runnerName, wtDir, auditorModel string, requirements, acceptanceCriteria []string) error {
	return RunCrossModelAuditWithOptions(ctx, registry, runnerName, wtDir, auditorModel, requirements, acceptanceCriteria, AuditOptions{Sandbox: true})
}

// RunCrossModelAuditWithOptions runs a read-only cross-model diff audit with explicit auditing options.
func RunCrossModelAuditWithOptions(ctx context.Context, registry *worker.Registry, runnerName, wtDir, auditorModel string, requirements, acceptanceCriteria []string, opts AuditOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultAuditTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			return context.DeadlineExceeded
		}
		if remaining < timeout {
			timeout = remaining
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	diffOut, diffTruncated := buildAuditDiffBounded(runCtx, wtDir)
	if diffTruncated || len(diffOut) > maxAuditDiffBytes {
		return fmt.Errorf("cross-model auditor (%s) AUDIT: INCONCLUSIVE: diff size exceeds %d-byte audit limit", auditorModel, maxAuditDiffBytes)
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

	if opts.RateLimiter != nil {
		if err := opts.RateLimiter.WaitIfRunnerCoolingDownContext(runCtx, runner); err != nil {
			return fmt.Errorf("cross-model auditor (%s) rate-limit wait failed: %w", auditorModel, err)
		}
		if err := opts.RateLimiter.AcquireSlotForRunnerContext(runCtx, runner); err != nil {
			return fmt.Errorf("cross-model auditor (%s) rate-limit acquire failed: %w", auditorModel, err)
		}
		defer opts.RateLimiter.ReleaseSlotForRunner(runner)
	}

	res, err := adapter.Run(runCtx, worker.RunRequest{
		WorkDir:          wtDir,
		Model:            auditorModel,
		Prompt:           b.String(),
		AuditMode:        true,
		Sandbox:          opts.Sandbox,
		Env:              worker.SanitizeWorkerEnv(nil, opts.ExcludeRules, opts.ForceInlineRules),
		ExcludeRules:     opts.ExcludeRules,
		ForceInlineRules: opts.ForceInlineRules,
		Timeout:          timeout,
	})
	out := strings.TrimSpace(res.AssistantText)
	if out == "" {
		out = strings.TrimSpace(res.RawOutput)
	}
	if err != nil {
		return fmt.Errorf("cross-model auditor (%s) failed: %w\n%s", auditorModel, err, trimTailLines(out, 20))
	}
	return validateAuditOutput(auditorModel, out)
}

func hasExplicitAuditPassLine(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		trimmed = strings.Trim(trimmed, "`*_~ ")
		trimmed = strings.TrimSpace(trimmed)
		trimmed = strings.TrimRight(trimmed, ".!")
		if strings.EqualFold(trimmed, "AUDIT: PASS") {
			return true
		}
	}
	return false
}

func validateAuditOutput(auditorModel, out string) error {
	if out == "" {
		return fmt.Errorf("cross-model auditor (%s) returned empty output (fail-closed)", auditorModel)
	}
	if strings.Contains(out, "AUDIT: FAIL") {
		return fmt.Errorf("cross-model auditor (%s) rejected diff:\n%s", auditorModel, trimTailLines(out, 20))
	}
	if strings.Contains(out, "AUDIT: INCONCLUSIVE") {
		return fmt.Errorf("cross-model auditor (%s) returned INCONCLUSIVE:\n%s", auditorModel, trimTailLines(out, 20))
	}
	verdict, parseErr := ParseVerdict(out)
	if parseErr == nil {
		switch verdict.Verdict {
		case "PASS":
			return nil
		case "FAIL":
			return fmt.Errorf("cross-model auditor (%s) rejected diff:\n%s", auditorModel, trimTailLines(out, 20))
		case "INCONCLUSIVE":
			return fmt.Errorf("cross-model auditor (%s) returned INCONCLUSIVE:\n%s", auditorModel, trimTailLines(out, 20))
		}
	}
	if hasExplicitAuditPassLine(out) {
		return nil
	}
	if parseErr != nil {
		return fmt.Errorf("cross-model auditor (%s) malformed output (fail-closed): %v\n%s", auditorModel, parseErr, trimTailLines(out, 20))
	}
	if verdict.Verdict != "" {
		return fmt.Errorf("cross-model auditor (%s) returned unsupported verdict %q (fail-closed):\n%s", auditorModel, verdict.Verdict, trimTailLines(out, 20))
	}
	return fmt.Errorf("cross-model auditor (%s) missing explicit PASS verdict (fail-closed):\n%s", auditorModel, trimTailLines(out, 20))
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

package gate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/verifier"
	"github.com/synt4xer/takt/internal/worker"
)

const maxErrorTailLines = 45

var (
	addedGoTopFuncRegex = regexp.MustCompile(`^\+func\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?:\[|\()`)
	addedGoMethodRegex  = regexp.MustCompile(`^\+func\s+\([^)]+\)\s+([a-z_][A-Za-z0-9_]*)\s*\(`)
)

// ConfigureProcessGroup places cmd in its own process group so timeouts kill child trees cleanly.
func ConfigureProcessGroup(cmd *exec.Cmd) {
	worker.ConfigureProcessGroup(cmd)
}

// RunShellCommand executes command via `sh -c` in dir with optional env.
func RunShellCommand(ctx context.Context, dir, command string, env []string) (string, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	ConfigureProcessGroup(cmd)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TrimTailLines returns at most the last maxLines lines of s.
func TrimTailLines(s string, maxLines int) string {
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

// RunDeterministicGate inspects worktree changes, runs gofmt, semantic diff checks,
// targeted_checks, and optional cross-model audit.
func RunDeterministicGate(ctx context.Context, wtDir string, t plan.Task, auditorModel string) ([]string, error) {
	return RunDeterministicGateWithRunner(ctx, wtDir, t, auditorModel, nil, "")
}

// RunDeterministicGateWithRunner runs the deterministic gate with an explicit
// runner registry and auditor runner name for cross-model audit.
func RunDeterministicGateWithRunner(ctx context.Context, wtDir string, t plan.Task, auditorModel string, registry *worker.Registry, auditorRunner string) ([]string, error) {
	return RunDeterministicGateWithRunnerAndWriter(ctx, wtDir, t, auditorModel, registry, auditorRunner, nil)
}

// RunDeterministicGateWithRunnerAndWriter runs the deterministic gate and routes
// human-readable check logs to logWriter (nil defaults to os.Stdout).
func RunDeterministicGateWithRunnerAndWriter(ctx context.Context, wtDir string, t plan.Task, auditorModel string, registry *worker.Registry, auditorRunner string, logWriter io.Writer) ([]string, error) {
	changed, deleted, err := vcs.InspectWorktreeChanges(wtDir, t.WritableFiles)
	if err != nil {
		return nil, err
	}

	var goFiles []string
	for _, f := range changed {
		if deleted[f] {
			continue
		}
		if strings.HasSuffix(f, ".go") {
			goFiles = append(goFiles, f)
		}
	}
	if len(goFiles) > 0 {
		args := append([]string{"-w"}, goFiles...)
		cmd := exec.CommandContext(ctx, "gofmt", args...)
		cmd.Dir = wtDir
		ConfigureProcessGroup(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("gofmt failed: %w\n%s", err, TrimTailLines(string(out), maxErrorTailLines))
		}
	}

	if err := RunLanguageFormattersAndSyntax(ctx, wtDir, changed, deleted); err != nil {
		return nil, err
	}

	if err := VerifyMultiLangDiffSemantics(wtDir, t, changed, deleted); err != nil {
		return nil, err
	}

	if err := RunTargetedChecksWithWriter(ctx, wtDir, t, logWriter); err != nil {
		return nil, err
	}

	if strings.TrimSpace(auditorModel) != "" {
		if err := verifier.RunCrossModelAuditWithRunner(ctx, registry, auditorRunner, wtDir, auditorModel, t.Requirements, t.AcceptanceCriteria); err != nil {
			return nil, err
		}
	}

	return changed, nil
}

func nonEmptyChecks(checks []string) []string {
	var out []string
	for _, c := range checks {
		if strings.TrimSpace(c) != "" {
			out = append(out, c)
		}
	}
	return out
}

func runChecksConcurrent(ctx context.Context, checks []string, runOne func(context.Context, string) error) error {
	if len(checks) == 0 {
		return nil
	}
	if len(checks) == 1 {
		return runOne(ctx, checks[0])
	}

	checkCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	for _, checkCmd := range checks {
		wg.Add(1)
		go func(cmd string) {
			defer wg.Done()
			if err := runOne(checkCtx, cmd); err != nil {
				errOnce.Do(func() {
					firstErr = err
					cancel()
				})
			}
		}(checkCmd)
	}
	wg.Wait()
	return firstErr
}

func resolveGateLogWriter(w io.Writer) io.Writer {
	if w != nil {
		return w
	}
	return os.Stdout
}

// RunTargetedChecks executes a task's targeted checks concurrently and cancels on first failure.
func RunTargetedChecks(ctx context.Context, wtDir string, t plan.Task) error {
	return runTargetedChecksWithWriter(ctx, wtDir, t, nil)
}

// RunTargetedChecksWithWriter is RunTargetedChecks with human-readable log output
// routed to logWriter (nil defaults to os.Stdout).
func RunTargetedChecksWithWriter(ctx context.Context, wtDir string, t plan.Task, logWriter io.Writer) error {
	return runTargetedChecksWithWriter(ctx, wtDir, t, logWriter)
}

func runTargetedChecks(ctx context.Context, wtDir string, t plan.Task) error {
	return runTargetedChecksWithWriter(ctx, wtDir, t, nil)
}

func runTargetedChecksWithWriter(ctx context.Context, wtDir string, t plan.Task, logWriter io.Writer) error {
	checks := nonEmptyChecks(t.TargetedChecks)
	if len(checks) == 0 {
		return nil
	}
	logOut := resolveGateLogWriter(logWriter)
	cacheRoot := ResolveCacheRoot(wtDir)
	return runChecksConcurrent(ctx, checks, func(checkCtx context.Context, checkCmd string) error {
		fp := ComputeCheckFingerprintForCommand(wtDir, checkCmd)
		if lookupCheckCache(cacheRoot, "targeted", fp, checkCmd, t.NonTestable) {
			fmt.Fprintf(logOut, "  [CACHE] targeted_check %q skipped (inputs unchanged)\n", checkCmd)
			return nil
		}
		out, err := RunShellCommand(checkCtx, wtDir, checkCmd, nil)
		if err != nil {
			return fmt.Errorf("targeted_check %q failed: %w\n%s", checkCmd, err, TrimTailLines(out, maxErrorTailLines))
		}
		if !t.NonTestable && IsGoTestCommand(checkCmd) && strings.Contains(out, "[no tests to run]") {
			return fmt.Errorf("targeted_check %q produced [no tests to run] (dummy or unmatched test pattern)", checkCmd)
		}
		storeCheckCache(cacheRoot, "targeted", fp, checkCmd, t.NonTestable)
		return nil
	})
}

// ShouldSkipWaveChecks reports whether waveChecks can be skipped for waveTasks/waveChangedFiles.
func ShouldSkipWaveChecks(waveChecks []string, waveTasks []plan.Task, waveChangedFiles []string) (bool, string) {
	var nonEmptyChecks []string
	for _, c := range waveChecks {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			nonEmptyChecks = append(nonEmptyChecks, trimmed)
		}
	}
	if len(nonEmptyChecks) == 0 {
		return true, ""
	}
	if len(waveChangedFiles) > 0 {
		allNonCode := true
		for _, f := range waveChangedFiles {
			if !vcs.IsNonCodeFile(f) {
				allNonCode = false
				break
			}
		}
		if allNonCode {
			return true, "all modified files in wave are non-code"
		}
	}
	if len(waveTasks) == 1 {
		covered := make(map[string]bool, len(waveTasks[0].TargetedChecks))
		for _, tc := range waveTasks[0].TargetedChecks {
			if trimmed := strings.TrimSpace(tc); trimmed != "" {
				covered[trimmed] = true
			}
		}
		allCovered := true
		for _, wc := range nonEmptyChecks {
			if !covered[wc] {
				allCovered = false
				break
			}
		}
		if allCovered {
			return true, "already covered by single-task targeted_checks"
		}
	}
	return false, ""
}

// RunWaveChecks executes wave-level checks in repoRoot unless skipped.
func RunWaveChecks(ctx context.Context, repoRoot string, waveNum int, checks []string, waveTasks []plan.Task, waveChangedFiles []string) error {
	return RunWaveChecksWithWriter(ctx, repoRoot, waveNum, checks, waveTasks, waveChangedFiles, nil)
}

// RunWaveChecksWithWriter is RunWaveChecks with human-readable log output routed
// to logWriter (nil defaults to os.Stdout).
func RunWaveChecksWithWriter(ctx context.Context, repoRoot string, waveNum int, checks []string, waveTasks []plan.Task, waveChangedFiles []string, logWriter io.Writer) error {
	logOut := resolveGateLogWriter(logWriter)
	if len(checks) == 0 {
		return nil
	}
	if skip, reason := ShouldSkipWaveChecks(checks, waveTasks, waveChangedFiles); skip {
		if reason != "" {
			fmt.Fprintf(logOut, "==> Skipping wave_checks (wave %d: %s)\n", waveNum, reason)
		}
		return nil
	}
	filtered := nonEmptyChecks(checks)
	if len(filtered) == 0 {
		return nil
	}
	fmt.Fprintf(logOut, "==> Running wave_checks (wave %d)\n", waveNum)
	cacheRoot := ResolveCacheRoot(repoRoot)
	return runChecksConcurrent(ctx, filtered, func(checkCtx context.Context, cmdStr string) error {
		fp := ComputeCheckFingerprintForCommand(repoRoot, cmdStr)
		if lookupCheckCache(cacheRoot, "wave", fp, cmdStr, false) {
			fmt.Fprintf(logOut, "  [CACHE] wave_check %q skipped (inputs unchanged)\n", cmdStr)
			return nil
		}
		fmt.Fprintf(logOut, "  $ %s\n", cmdStr)
		if out, err := RunShellCommand(checkCtx, repoRoot, cmdStr, nil); err != nil {
			return fmt.Errorf("wave_check %q (wave %d) failed: %w\n%s", cmdStr, waveNum, err, TrimTailLines(out, maxErrorTailLines))
		}
		storeCheckCache(cacheRoot, "wave", fp, cmdStr, false)
		return nil
	})
}

// VerifyGoDiffSemantics checks for untested behavioral Go changes and unreferenced newly added symbols.
func VerifyGoDiffSemantics(wtDir string, t plan.Task, changed []string, deleted map[string]bool) error {
	if _, err := os.Stat(filepath.Join(wtDir, "go.mod")); err != nil {
		return nil
	}
	var nonTestGo []string
	hasTestGoChange := false
	for _, f := range changed {
		if deleted[f] {
			continue
		}
		if strings.HasSuffix(f, "_test.go") {
			hasTestGoChange = true
			continue
		}
		if strings.HasSuffix(f, ".go") {
			nonTestGo = append(nonTestGo, f)
		}
	}
	if len(nonTestGo) == 0 {
		return nil
	}

	diffLines, addedCodeLines, err := collectGoAddedDiffLines(wtDir, nonTestGo)
	if err != nil {
		return nil
	}

	if !t.NonTestable && !hasTestGoChange && allowsTestFile(t.WritableFiles, "_test.go") {
		if addedCodeLines >= 5 || hasAddedFuncDecl(diffLines) {
			return errors.New(`behavioral Go changes require new or updated *_test.go tests (set "non_testable": true if untestable)`)
		}
	}

	addedFuncs := extractAddedGoFuncNames(diffLines)
	if len(addedFuncs) > 0 {
		unreferenced, err := findUnreferencedGoSymbols(wtDir, addedFuncs)
		if err == nil && len(unreferenced) > 0 {
			return fmt.Errorf("unreferenced newly added Go symbol(s) in diff: %s", strings.Join(unreferenced, ", "))
		}
	}
	return nil
}

func allowsTestFile(allowlist []string, suffix string) bool {
	for _, raw := range allowlist {
		entry := vcs.NormalizeAllowlistEntry(raw)
		if entry == "" {
			continue
		}
		if strings.HasSuffix(entry, "/") || strings.HasSuffix(entry, suffix) || strings.Contains(entry, "*") {
			return true
		}
	}
	return false
}

func collectGoAddedDiffLines(wtDir string, files []string) ([]string, int, error) {
	trackedSet := make(map[string]bool, len(files))
	if len(files) > 0 {
		lsArgs := append([]string{"ls-files", "-z", "--"}, files...)
		if out, err := vcs.GitOutput(wtDir, lsArgs...); err == nil {
			for _, entry := range strings.Split(out, "\x00") {
				entry = strings.TrimSpace(entry)
				if entry != "" {
					trackedSet[filepath.ToSlash(entry)] = true
				}
			}
		} else {
			for _, f := range files {
				if err := vcs.GitRun(wtDir, "ls-files", "--error-unmatch", f); err == nil {
					trackedSet[filepath.ToSlash(f)] = true
				}
			}
		}
	}

	var tracked []string
	var untracked []string
	for _, f := range files {
		if trackedSet[filepath.ToSlash(f)] {
			tracked = append(tracked, f)
		} else {
			untracked = append(untracked, f)
		}
	}

	var lines []string
	addedCode := 0
	if len(tracked) > 0 {
		args := append([]string{"diff", "-U0", "HEAD", "--"}, tracked...)
		if out, err := vcs.GitOutput(wtDir, args...); err == nil {
			for _, ln := range strings.Split(out, "\n") {
				if strings.HasPrefix(ln, "+++") || !strings.HasPrefix(ln, "+") {
					continue
				}
				lines = append(lines, ln)
				trimmed := strings.TrimSpace(strings.TrimPrefix(ln, "+"))
				if trimmed != "" && !strings.HasPrefix(trimmed, "//") {
					addedCode++
				}
			}
		}
	}
	for _, f := range untracked {
		data, err := os.ReadFile(filepath.Join(wtDir, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		for _, ln := range strings.Split(string(data), "\n") {
			lines = append(lines, "+"+ln)
			trimmed := strings.TrimSpace(ln)
			if trimmed != "" && !strings.HasPrefix(trimmed, "//") {
				addedCode++
			}
		}
	}
	return lines, addedCode, nil
}

func hasAddedFuncDecl(diffLines []string) bool {
	for _, ln := range diffLines {
		if addedGoTopFuncRegex.MatchString(ln) || addedGoMethodRegex.MatchString(ln) {
			return true
		}
	}
	return false
}

func extractAddedGoFuncNames(diffLines []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, ln := range diffLines {
		name := ""
		if m := addedGoTopFuncRegex.FindStringSubmatch(ln); len(m) > 1 {
			name = m[1]
		} else if m := addedGoMethodRegex.FindStringSubmatch(ln); len(m) > 1 {
			name = m[1]
		}
		if name == "" || name == "init" || name == "main" {
			continue
		}
		if strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Benchmark") || strings.HasPrefix(name, "Example") || strings.HasPrefix(name, "Fuzz") {
			continue
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func findUnreferencedGoSymbols(wtDir string, addedFuncs []string) ([]string, error) {
	if len(addedFuncs) == 0 {
		return nil, nil
	}
	type symbolMatcher struct {
		name   string
		needle []byte
		re     *regexp.Regexp
		count  int
	}
	matchers := make([]symbolMatcher, len(addedFuncs))
	for i, fn := range addedFuncs {
		matchers[i] = symbolMatcher{
			name:   fn,
			needle: []byte(fn),
			re:     regexp.MustCompile(`\b` + regexp.QuoteMeta(fn) + `\b`),
		}
	}
	remaining := len(matchers)

	err := filepath.WalkDir(wtDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == ".worktrees" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			return nil
		}
		for i := range matchers {
			if matchers[i].count >= 2 {
				continue
			}
			if !bytes.Contains(data, matchers[i].needle) {
				continue
			}
			matchers[i].count += len(matchers[i].re.FindAllIndex(data, 2-matchers[i].count))
			if matchers[i].count >= 2 {
				remaining--
				if remaining == 0 {
					return filepath.SkipAll
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var unreferenced []string
	for _, m := range matchers {
		if m.count <= 1 {
			unreferenced = append(unreferenced, m.name)
		}
	}
	return unreferenced, nil
}

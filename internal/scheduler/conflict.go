package scheduler

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/synt4xer/takt/internal/gate"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

const maxConflictPromptBytes = 24 * 1024

type conflictSnapshotEntry struct {
	data   []byte
	exists bool
	mode   os.FileMode
}

func snapshotConflictFiles(repoRoot string, conflictFiles []string) (map[string]conflictSnapshotEntry, error) {
	snap := make(map[string]conflictSnapshotEntry, len(conflictFiles))
	for _, cf := range conflictFiles {
		norm := vcs.NormalizeRelPath(cf)
		if norm == "" {
			continue
		}
		abs := filepath.Join(repoRoot, filepath.FromSlash(norm))
		info, err := os.Stat(abs)
		if err != nil {
			if os.IsNotExist(err) {
				snap[norm] = conflictSnapshotEntry{exists: false}
				continue
			}
			return nil, fmt.Errorf("stat %s: %w", norm, err)
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", norm, err)
		}
		snap[norm] = conflictSnapshotEntry{data: data, exists: true, mode: info.Mode().Perm()}
	}
	return snap, nil
}

func restoreConflictSnapshot(repoRoot string, snap map[string]conflictSnapshotEntry) error {
	var errs []string
	for norm, entry := range snap {
		abs := filepath.Join(repoRoot, filepath.FromSlash(norm))
		if !entry.exists {
			if rmErr := os.Remove(abs); rmErr != nil && !os.IsNotExist(rmErr) {
				errs = append(errs, fmt.Sprintf("remove %s: %v", norm, rmErr))
			}
			continue
		}
		if dirErr := os.MkdirAll(filepath.Dir(abs), 0o755); dirErr != nil {
			errs = append(errs, fmt.Sprintf("mkdir for %s: %v", norm, dirErr))
			continue
		}
		mode := entry.mode
		if mode == 0 {
			mode = 0o644
		}
		if wErr := os.WriteFile(abs, entry.data, mode); wErr != nil {
			errs = append(errs, fmt.Sprintf("restore %s: %v", norm, wErr))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("restore conflict snapshot: %s", strings.Join(errs, "; "))
	}
	return nil
}

func baselinePorcelain(repoRoot string) (map[string]struct{}, bool) {
	out, err := vcs.GitOutput(repoRoot, "status", "--porcelain", "-uall")
	if err != nil {
		return nil, false
	}
	baseline := make(map[string]struct{})
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		p := vcs.ParsePorcelainPath(line)
		if p == "" {
			continue
		}
		baseline[vcs.NormalizeRelPath(p)] = struct{}{}
	}
	return baseline, true
}

func outOfScopeChanges(repoRoot string, conflictFiles []string, baseline map[string]struct{}) ([]string, error) {
	out, err := vcs.GitOutput(repoRoot, "status", "--porcelain", "-uall")
	if err != nil {
		return nil, fmt.Errorf("git status --porcelain: %w", err)
	}
	allow := make([]string, 0, len(conflictFiles))
	for _, cf := range conflictFiles {
		if n := vcs.NormalizeRelPath(cf); n != "" {
			allow = append(allow, n)
		}
	}
	var offenders []string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		p := vcs.ParsePorcelainPath(line)
		if p == "" {
			continue
		}
		norm := vcs.NormalizeRelPath(p)
		if norm == "" {
			continue
		}
		if _, wasBaseline := baseline[norm]; wasBaseline {
			continue
		}
		if norm == "node_modules" || strings.HasPrefix(norm, "node_modules/") {
			continue
		}
		if vcs.MatchesAllowlist(norm, allow) {
			continue
		}
		offenders = append(offenders, norm)
	}
	return offenders, nil
}

func cleanupOutOfScope(repoRoot string, offenders []string, baseline map[string]struct{}) error {
	var errs []string
	for _, norm := range offenders {
		if _, err := vcs.GitOutput(repoRoot, "ls-files", "--error-unmatch", "--", norm); err == nil {
			if _, err := vcs.GitOutput(repoRoot, "reset", "-q", "HEAD", "--", norm); err != nil {
				// Cherry-pick conflict state may reject reset here; best effort checkout below.
				_ = err
			}
			abs := filepath.Join(repoRoot, filepath.FromSlash(norm))
			_ = os.Remove(abs)
			if _, coErr := vcs.GitOutput(repoRoot, "checkout", "--", norm); coErr != nil {
				if _, showErr := vcs.GitOutput(repoRoot, "show", "HEAD:"+norm); showErr == nil {
					if data, readErr := vcs.GitOutput(repoRoot, "show", "HEAD:"+norm); readErr == nil {
						_ = os.MkdirAll(filepath.Dir(abs), 0o755)
						_ = os.WriteFile(abs, []byte(data), 0o644)
					} else {
						errs = append(errs, fmt.Sprintf("restore tracked %s: %v", norm, coErr))
					}
				} else {
					errs = append(errs, fmt.Sprintf("restore tracked %s: %v", norm, coErr))
				}
			}
		} else {
			abs := filepath.Join(repoRoot, filepath.FromSlash(norm))
			if rmErr := os.RemoveAll(abs); rmErr != nil && !os.IsNotExist(rmErr) {
				errs = append(errs, fmt.Sprintf("remove untracked %s: %v", norm, rmErr))
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("cleanup out-of-scope: %s", strings.Join(errs, "; "))
	}
	return nil
}

func filesWithConflictMarkers(repoRoot string, conflictFiles []string) ([]string, error) {
	var bad []string
	for _, cf := range conflictFiles {
		norm := vcs.NormalizeRelPath(cf)
		if norm == "" {
			continue
		}
		abs := filepath.Join(repoRoot, filepath.FromSlash(norm))
		data, err := os.ReadFile(abs)
		if err != nil {
			if os.IsNotExist(err) {
				bad = append(bad, norm+": missing")
				continue
			}
			return nil, fmt.Errorf("read %s: %w", norm, err)
		}
		if hasConflictMarker(string(data)) {
			bad = append(bad, norm)
		}
	}
	return bad, nil
}

func hasConflictMarker(content string) bool {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if strings.HasPrefix(line, "<<<<<<<") || strings.HasPrefix(line, ">>>>>>>") {
			return true
		}
		if line == "=======" || strings.HasPrefix(line, "=======") && len(line) == 7 {
			return true
		}
	}
	return false
}

// ResolveMergeConflicts invokes a bounded micro-task worker to resolve git conflict markers
// in conflictFiles inside repoRoot, then enforces post-run scope (no out-of-scope edits/untracked
// files) and marker-free state before re-verifying with the task's deterministic targeted checks.
// On any post-run validation failure the original conflicted contents are restored and
// out-of-scope changes are removed, so repoRoot is never left with unapproved partial edits.
func ResolveMergeConflicts(
	ctx context.Context,
	repoRoot string,
	p *plan.Plan,
	t plan.Task,
	cfg RunConfig,
	registry *worker.Registry,
	conflictFiles []string,
) error {
	if len(conflictFiles) == 0 {
		return nil
	}
	snapshot, err := snapshotConflictFiles(repoRoot, conflictFiles)
	if err != nil {
		return fmt.Errorf("snapshot conflict files: %w", err)
	}
	baseline, inRepo := baselinePorcelain(repoRoot)
	prompt := buildConflictResolutionPrompt(repoRoot, t, conflictFiles)
	runnerName := plan.ResolveTaskRunner(t, p, cfg.Runner)
	model := ""
	if p != nil {
		model = strings.TrimSpace(p.Model)
	}
	if strings.TrimSpace(t.Model) != "" {
		model = strings.TrimSpace(t.Model)
	}
	timeout := 2 * time.Minute
	if cfg.Timeout > 0 && cfg.Timeout < timeout {
		timeout = cfg.Timeout
	}
	resCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	env := worker.SanitizeWorkerEnv(os.Environ(), p.ExcludeRules, p.ForceInlineRules)
	var runErr error
	_, _, runErr = runTaskWithAdapter(resCtx, registry, runnerName, worker.RunRequest{
		TaskID:      t.ID + "-merge",
		WorkDir:     repoRoot,
		Model:       model,
		Thinking:    "medium",
		Prompt:      prompt,
		LogPath:     filepath.Join(repoRoot, ".agents", "logs", fmt.Sprintf("%s-merge.log", t.ID)),
		Timeout:     timeout,
		IdleTimeout: cfg.IdleTimeout,
		Sandbox:     cfg.Sandbox,
		Env:         env,
		Attempt:     1,
		MaxAttempts: 1,
	})
	rollback := func() error {
		var errs []string
		if rbErr := restoreConflictSnapshot(repoRoot, snapshot); rbErr != nil {
			errs = append(errs, rbErr.Error())
		}
		if inRepo {
			if out, oErr := outOfScopeChanges(repoRoot, conflictFiles, baseline); oErr == nil {
				if cErr := cleanupOutOfScope(repoRoot, out, baseline); cErr != nil {
					errs = append(errs, cErr.Error())
				}
			}
		}
		if len(errs) > 0 {
			return fmt.Errorf("%s", strings.Join(errs, "; "))
		}
		return nil
	}

	if runErr != nil {
		wrapped := fmt.Errorf("conflict resolver worker (%s): %w", runnerName, runErr)
		if rbErr := rollback(); rbErr != nil {
			return fmt.Errorf("%w; rollback: %v", wrapped, rbErr)
		}
		return wrapped
	}

	var validationErrs []string
	if markers, mErr := filesWithConflictMarkers(repoRoot, conflictFiles); mErr != nil {
		validationErrs = append(validationErrs, mErr.Error())
	} else if len(markers) > 0 {
		validationErrs = append(validationErrs, fmt.Sprintf("conflict markers remain in %s after resolver", strings.Join(markers, ", ")))
	}
	if inRepo {
		if out, oErr := outOfScopeChanges(repoRoot, conflictFiles, baseline); oErr != nil {
			validationErrs = append(validationErrs, fmt.Sprintf("check out-of-scope changes: %v", oErr))
		} else if len(out) > 0 {
			validationErrs = append(validationErrs, fmt.Sprintf("conflict resolver modified out-of-scope files: %s", strings.Join(out, ", ")))
		}
	}
	if len(validationErrs) > 0 {
		wrapped := fmt.Errorf("%s", strings.Join(validationErrs, "; "))
		if rbErr := rollback(); rbErr != nil {
			return fmt.Errorf("%w; rollback: %v", wrapped, rbErr)
		}
		return wrapped
	}

	if err := gate.RunTargetedChecks(ctx, repoRoot, t); err != nil {
		wrapped := fmt.Errorf("post-conflict targeted check failed: %w", err)
		if rbErr := rollback(); rbErr != nil {
			return fmt.Errorf("%w; rollback: %v", wrapped, rbErr)
		}
		return wrapped
	}
	return nil
}

func buildConflictResolutionPrompt(repoRoot string, t plan.Task, conflictFiles []string) string {
	var b strings.Builder
	b.WriteString("You are resolving a git cherry-pick merge conflict in the integration repository.\n")
	b.WriteString("Rules:\n")
	b.WriteString("1. Edit ONLY the conflicted files listed below to remove all <<<<<<<, =======, >>>>>>> markers.\n")
	b.WriteString("2. Preserve both sides' intended functionality cleanly.\n")
	b.WriteString("3. Do NOT run git add, git commit, git cherry-pick, or git reset.\n\n")
	b.WriteString(fmt.Sprintf("## Task Context\n- ID: %s\n- Title: %s\n", t.ID, t.Title))
	if len(t.Requirements) > 0 {
		b.WriteString("- Requirements:\n")
		for _, r := range t.Requirements {
			b.WriteString("  - " + r + "\n")
		}
	}
	b.WriteString("\n## Conflicted Files\n")
	budget := maxConflictPromptBytes
	for _, rel := range conflictFiles {
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			b.WriteString(fmt.Sprintf("### %s\n(unreadable: %v)\n\n", rel, err))
			continue
		}
		snippet, truncated := plan.TruncateUTF8Safe(string(data), budget)
		budget -= len(snippet)
		b.WriteString(fmt.Sprintf("### %s\n```\n%s\n```\n", rel, snippet))
		if truncated {
			b.WriteString("<!-- truncated -->\n")
		}
		b.WriteString("\n")
		if budget <= 0 {
			break
		}
	}
	return b.String()
}

package vcs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const maxCopyDepth = 32

// WorktreeOptions configures PrepareWorktree for a task.
type WorktreeOptions struct {
	Context          context.Context
	TaskID           string
	TaskStatus       string
	NeedsNodeModules bool
	WorktreeCopies   []string
	SetupCmd         string
	SkipWorker       bool
	Sandbox          bool
	ExcludeRules     []string
	ForceInlineRules []string
	// GitLock, when non-nil, serializes only git worktree metadata operations
	// so symlink, asset copies, and SetupCmd can run concurrently across tasks.
	GitLock *sync.Mutex
}

// AcquireOrchestratorLock acquires an advisory exclusive flock on .agents/.orchestrator.lock.
func AcquireOrchestratorLock(repoRoot string) (func(), error) {
	agentsDir := filepath.Join(repoRoot, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir .agents for lock: %w", err)
	}
	lockPath := filepath.Join(agentsDir, ".orchestrator.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another takt instance is running (lock %s): %w", lockPath, err)
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "pid=%d\nstarted_at=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	_ = f.Sync()
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// PrepareWorktree creates or reuses a task git worktree, symlinks node_modules if requested,
// copies worktree_copies assets, and runs SetupCmd if configured.
func PrepareWorktree(repoRoot string, opts WorktreeOptions) (string, error) {
	wtDir := filepath.Join(repoRoot, ".worktrees", opts.TaskID)
	branch := "wt/" + opts.TaskID
	created := false

	if err := func() error {
		if opts.GitLock != nil {
			opts.GitLock.Lock()
			defer opts.GitLock.Unlock()
		}
		_, statErr := os.Stat(wtDir)
		if opts.SkipWorker && statErr != nil {
			return fmt.Errorf("existing worktree %s not found for -skip-worker: %w", wtDir, statErr)
		}

		if !opts.SkipWorker && statErr != nil {
			if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
				return err
			}
			if (opts.TaskStatus == "GATE_PASSED" || opts.TaskStatus == "INTEGRATE_FAILED") &&
				GitRun(repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch) == nil {
				if err := GitRun(repoRoot, "worktree", "add", wtDir, branch); err != nil {
					return err
				}
			} else if err := GitRun(repoRoot, "worktree", "add", "-B", branch, wtDir, "HEAD"); err != nil {
				return err
			}
			created = true
		} else if !opts.SkipWorker && statErr == nil {
			AutoRebaseWorktreeIfStale(repoRoot, wtDir)
		}
		return nil
	}(); err != nil {
		return "", err
	}

	if opts.NeedsNodeModules {
		rootNM := filepath.Join(repoRoot, "node_modules")
		if info, err := os.Stat(rootNM); err == nil && info.IsDir() {
			wtNM := filepath.Join(wtDir, "node_modules")
			if _, err := os.Lstat(wtNM); os.IsNotExist(err) {
				if err := os.Symlink(rootNM, wtNM); err != nil {
					return "", fmt.Errorf("symlink node_modules: %w", err)
				}
			}
		}
	}

	if err := CopyWorktreeAssets(repoRoot, wtDir, opts.WorktreeCopies); err != nil {
		return "", err
	}

	if created && strings.TrimSpace(opts.SetupCmd) != "" {
		ctx := opts.Context
		if ctx == nil {
			ctx = context.Background()
		}
		if err := runCachedSetupCmd(ctx, repoRoot, wtDir, opts); err != nil {
			return "", err
		}
	}

	return wtDir, nil
}

// CopyWorktreeAssets idempotently copies relative paths from repoRoot into wtDir.
func CopyWorktreeAssets(repoRoot, wtDir string, entries []string) error {
	seen := make(map[string]bool, len(entries))
	for _, raw := range entries {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") {
			return fmt.Errorf("worktree_copies path must be relative: %q", raw)
		}
		rel := NormalizeRelPath(trimmed)
		if rel == "" || rel == ".." || strings.HasPrefix(rel, "../") {
			return fmt.Errorf("worktree_copies path escapes repository root: %q", raw)
		}
		if seen[rel] {
			continue
		}
		seen[rel] = true

		src := filepath.Join(repoRoot, filepath.FromSlash(rel))
		if _, err := os.Lstat(src); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return fmt.Errorf("stat worktree_copies %q: %w", rel, err)
		}
		if err := validateCopyPathBoundary(src); err != nil {
			return fmt.Errorf("copy worktree_copies %q: %w", rel, err)
		}

		dst := filepath.Join(wtDir, filepath.FromSlash(rel))
		if err := cloneOrCopyPath(src, dst); err != nil {
			return fmt.Errorf("copy worktree_copies %q: %w", rel, err)
		}
	}
	return nil
}

// validateCopyPathBoundary ensures symlinks inside src resolve within src's root.
func validateCopyPathBoundary(src string) error {
	rootBound := filepath.Clean(src)
	if resolved, err := filepath.EvalSymlinks(rootBound); err == nil {
		rootBound = resolved
	}
	return validateCopyPathBoundaryDepth(src, 0, rootBound)
}

func validateCopyPathBoundaryDepth(src string, depth int, rootBound string) error {
	if depth > maxCopyDepth {
		return fmt.Errorf("validateCopyPathBoundary exceeded max depth %d at %s", maxCopyDepth, src)
	}
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(src)
		if err != nil {
			return fmt.Errorf("resolve symlink %q: %w", src, err)
		}
		rel, relErr := filepath.Rel(rootBound, resolved)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("symlink %q escapes repository boundary (%s)", src, resolved)
		}
		return nil
	}
	if !info.IsDir() {
		return nil
	}
	children, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := validateCopyPathBoundaryDepth(filepath.Join(src, child.Name()), depth+1, rootBound); err != nil {
			return err
		}
	}
	return nil
}

// CopyPathRecursive copies a file or directory recursively with symlink-escape and depth guards.
func CopyPathRecursive(src, dst string, info os.FileInfo) error {
	rootBound := filepath.Clean(src)
	if resolved, err := filepath.EvalSymlinks(rootBound); err == nil {
		rootBound = resolved
	}
	return copyPathRecursiveDepth(src, dst, info, 0, rootBound)
}

func copyPathRecursiveDepth(src, dst string, info os.FileInfo, depth int, rootBound string) error {
	if depth > maxCopyDepth {
		return fmt.Errorf("copyPathRecursive exceeded max depth %d at %s", maxCopyDepth, src)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(src)
		if err != nil {
			return fmt.Errorf("resolve symlink %q: %w", src, err)
		}
		rel, relErr := filepath.Rel(rootBound, resolved)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("symlink %q escapes repository boundary (%s)", src, resolved)
		}
		targetInfo, err := os.Stat(resolved)
		if err != nil {
			return err
		}
		return copyPathRecursiveDepth(resolved, dst, targetInfo, depth+1, rootBound)
	}
	if info.IsDir() {
		if dstInfo, err := os.Lstat(dst); err == nil && !dstInfo.IsDir() {
			if rmErr := os.Remove(dst); rmErr != nil {
				return rmErr
			}
		}
		if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
			return err
		}
		items, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, item := range items {
			childSrc := filepath.Join(src, item.Name())
			childDst := filepath.Join(dst, item.Name())
			childInfo, err := os.Lstat(childSrc)
			if err != nil {
				return err
			}
			if err := copyPathRecursiveDepth(childSrc, childDst, childInfo, depth+1, rootBound); err != nil {
				return err
			}
		}
		return nil
	}

	if _, err := os.Lstat(dst); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// InspectWorktreeChanges returns changed files and deleted-file map in wtDir, rejecting out-of-scope edits.
func InspectWorktreeChanges(wtDir string, allowlist []string) ([]string, map[string]bool, error) {
	porcelain, err := GitOutput(wtDir, "status", "--porcelain", "-uall")
	if err != nil {
		return nil, nil, fmt.Errorf("worktree git status: %w", err)
	}
	var changed []string
	deleted := make(map[string]bool)
	var forbidden []string

	for _, line := range strings.Split(porcelain, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		p := ParsePorcelainPath(line)
		if p == "" {
			continue
		}
		norm := NormalizeRelPath(p)
		if norm == "node_modules" || strings.HasPrefix(norm, "node_modules/") {
			continue
		}
		if norm == ".agents" || strings.HasPrefix(norm, ".agents/") {
			forbidden = append(forbidden, norm)
			continue
		}
		if !MatchesAllowlist(norm, allowlist) {
			forbidden = append(forbidden, norm)
			continue
		}
		changed = append(changed, norm)
		if len(line) >= 2 && (line[0] == 'D' || line[1] == 'D') {
			deleted[norm] = true
		}
	}

	if len(forbidden) > 0 {
		return nil, nil, fmt.Errorf("out-of-scope or forbidden files modified: %s", strings.Join(forbidden, ", "))
	}
	if len(changed) == 0 {
		return nil, nil, errors.New("zero writable changes produced")
	}
	return changed, deleted, nil
}

// CleanupOutOfScopeFiles reverts or removes files modified outside allowlist in wtDir.
func CleanupOutOfScopeFiles(wtDir string, allowlist []string) ([]string, error) {
	porcelain, err := GitOutput(wtDir, "status", "--porcelain", "-uall")
	if err != nil {
		return nil, fmt.Errorf("worktree git status: %w", err)
	}
	var cleaned []string
	for _, line := range strings.Split(porcelain, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		p := ParsePorcelainPath(line)
		if p == "" {
			continue
		}
		norm := NormalizeRelPath(p)
		if norm == "node_modules" || strings.HasPrefix(norm, "node_modules/") {
			continue
		}
		isForbidden := norm == ".agents" || strings.HasPrefix(norm, ".agents/") || !MatchesAllowlist(norm, allowlist)
		if !isForbidden {
			continue
		}
		if _, err := GitOutput(wtDir, "ls-files", "--error-unmatch", "--", norm); err == nil {
			_, _ = GitOutput(wtDir, "reset", "-q", "HEAD", "--", norm)
			if _, coErr := GitOutput(wtDir, "checkout", "--", norm); coErr != nil {
				return cleaned, fmt.Errorf("restore tracked out-of-scope %s: %w", norm, coErr)
			}
		} else {
			target := filepath.Join(wtDir, filepath.FromSlash(norm))
			if rmErr := os.RemoveAll(target); rmErr != nil {
				return cleaned, fmt.Errorf("remove untracked out-of-scope %s: %w", norm, rmErr)
			}
		}
		cleaned = append(cleaned, norm)
	}
	return cleaned, nil
}

// HasUncommittedWorktreeChanges reports whether wtDir has uncommitted git changes.
func HasUncommittedWorktreeChanges(wtDir string) bool {
	out, err := GitOutput(wtDir, "status", "--porcelain", "-uall")
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) != ""
}

// HasUnintegratedWorktreeCommit reports whether wt/<taskID> has commits ahead of HEAD.
func HasUnintegratedWorktreeCommit(repoRoot, taskID string) bool {
	branch := "wt/" + taskID
	out, err := GitOutput(repoRoot, "rev-list", "--count", "HEAD.."+branch)
	if err != nil {
		return false
	}
	n, convErr := strconv.Atoi(strings.TrimSpace(out))
	return convErr == nil && n > 0
}

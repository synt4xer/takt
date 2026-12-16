package vcs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// IntegrateWorktree commits changedFiles in wtDir, merges/cherry-picks onto repoRoot HEAD,
// and cleans up the worktree.
// CommitWorktree stages changedFiles in wtDir and creates the task commit,
// returning the resulting worktree HEAD SHA. If changedFiles is empty, it verifies
// an unintegrated commit already exists on wt/<taskID>.
func CommitWorktree(repoRoot, wtDir, taskID, commitMsg string, changedFiles []string) (string, error) {
	if len(changedFiles) > 0 {
		addArgs := append([]string{"add", "--"}, changedFiles...)
		if err := GitRun(wtDir, addArgs...); err != nil {
			return "", fmt.Errorf("git add in worktree: %w", err)
		}
		if err := GitRun(wtDir, "commit", "-m", commitMsg); err != nil {
			_ = GitRun(wtDir, "reset", "-q", "HEAD")
			return "", fmt.Errorf("git commit in worktree: %w", err)
		}
	} else if !HasUnintegratedWorktreeCommit(repoRoot, taskID) {
		return "", errors.New("no changed files or unintegrated commit in worktree")
	}

	wtHead, err := GitOutput(wtDir, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("worktree rev-parse HEAD: %w", err)
	}
	return strings.TrimSpace(wtHead), nil
}

// MergeWorktree fast-forwards or cherry-picks wtHead from wt/<taskID> into repoRoot,
// returning the short commit hash on the integrated HEAD.
func MergeWorktree(repoRoot, taskID, wtHead string) (string, error) {
	return MergeWorktreeWithResolver(repoRoot, taskID, wtHead, nil)
}

// MergeWorktreeWithResolver fast-forwards or cherry-picks wtHead from wt/<taskID> into repoRoot.
// When cherry-pick hits merge conflicts and resolver is non-nil, it invokes resolver(conflictFiles),
// verifies no conflict markers remain, stages the resolved files, and finishes cherry-pick.
func MergeWorktreeWithResolver(repoRoot, taskID, wtHead string, resolver func(conflictFiles []string) error) (string, error) {
	branch := "wt/" + taskID
	if err := GitRun(repoRoot, "merge", "--ff-only", branch); err != nil {
		if cpErr := GitRun(repoRoot, "cherry-pick", wtHead); cpErr != nil {
			conflictFiles := listConflictedFiles(repoRoot)
			if len(conflictFiles) == 0 || resolver == nil {
				_ = GitRun(repoRoot, "cherry-pick", "--abort")
				return "", fmt.Errorf("merge --ff-only failed (%v) and cherry-pick failed: %w", err, cpErr)
			}
			if resErr := resolver(conflictFiles); resErr != nil {
				_ = GitRun(repoRoot, "cherry-pick", "--abort")
				return "", fmt.Errorf("semantic conflict resolution failed: %w", resErr)
			}
			for _, cf := range conflictFiles {
				if hasConflictMarkers(filepath.Join(repoRoot, filepath.FromSlash(cf))) {
					_ = GitRun(repoRoot, "cherry-pick", "--abort")
					return "", fmt.Errorf("conflict markers remain in %s after resolution", cf)
				}
			}
			addArgs := append([]string{"add", "--"}, conflictFiles...)
			if addErr := GitRun(repoRoot, addArgs...); addErr != nil {
				_ = GitRun(repoRoot, "cherry-pick", "--abort")
				return "", fmt.Errorf("stage resolved conflicts: %w", addErr)
			}
			if rem := listConflictedFiles(repoRoot); len(rem) > 0 {
				_ = GitRun(repoRoot, "cherry-pick", "--abort")
				return "", fmt.Errorf("unresolved files remain: %s", strings.Join(rem, ", "))
			}
			contCtx, contCancel := context.WithTimeout(context.Background(), defaultGitTimeout)
			contCmd := exec.CommandContext(contCtx, "git", "-C", repoRoot, "cherry-pick", "--continue", "--no-edit")
			contCmd.Env = append(os.Environ(), "GIT_EDITOR=true", "GIT_TERMINAL_PROMPT=0")
			contOut, contErr := contCmd.CombinedOutput()
			contCancel()
			if contErr != nil {
				_ = GitRun(repoRoot, "cherry-pick", "--abort")
				return "", fmt.Errorf("cherry-pick --continue failed: %w (%s)", contErr, strings.TrimSpace(string(contOut)))
			}
		}
	}

	shortHash, err := GitOutput(repoRoot, "rev-parse", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("rev-parse integrated HEAD: %w", err)
	}
	return strings.TrimSpace(shortHash), nil
}

func listConflictedFiles(repoRoot string) []string {
	out, err := GitOutput(repoRoot, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if trimmed := NormalizeRelPath(line); trimmed != "" {
			files = append(files, trimmed)
		}
	}
	return files
}

func hasConflictMarkers(absPath string) bool {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "<<<<<<<") || strings.HasPrefix(line, "=======") || strings.HasPrefix(line, ">>>>>>>") {
			return true
		}
	}
	return false
}

// IntegrateWorktree commits task changes in wtDir, merges them into repoRoot, and cleans up the worktree.
func IntegrateWorktree(repoRoot, wtDir, taskID, commitMsg string, changedFiles []string, onClean func(string)) (string, error) {
	wtHead, err := CommitWorktree(repoRoot, wtDir, taskID, commitMsg, changedFiles)
	if err != nil {
		return "", err
	}
	shortHash, err := MergeWorktree(repoRoot, taskID, wtHead)
	if err != nil {
		return "", err
	}
	if err := CleanWorktree(repoRoot, taskID, onClean); err != nil {
		return "", fmt.Errorf("cleanup worktree: %w", err)
	}
	return shortHash, nil
}

// CleanWorktree removes .worktrees/<taskID>, deletes wt/<taskID>, and invokes onClean if non-nil.
// CleanWorktree removes a task's worktree directory, deletes its wt/<taskID> branch, and runs onClean.
func CleanWorktree(repoRoot, taskID string, onClean func(string)) error {
	return CleanWorktreeWithLock(repoRoot, taskID, nil, onClean)
}

// CleanWorktreeWithLock removes a task's worktree directory outside gitLock and serializes
// only git worktree metadata pruning and branch deletion under gitLock.
func CleanWorktreeWithLock(repoRoot, taskID string, gitLock *sync.Mutex, onClean func(string)) error {
	wtDir := filepath.Join(repoRoot, ".worktrees", taskID)
	wtNM := filepath.Join(wtDir, "node_modules")
	if info, err := os.Lstat(wtNM); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(wtNM); err != nil {
			return fmt.Errorf("unlink node_modules symlink: %w", err)
		}
	}

	removedDir := false
	if _, err := os.Stat(wtDir); err == nil {
		if rmErr := os.RemoveAll(wtDir); rmErr == nil {
			removedDir = true
		}
	}

	if err := func() error {
		if gitLock != nil {
			gitLock.Lock()
			defer gitLock.Unlock()
		}
		if _, err := os.Stat(wtDir); err == nil {
			if err := GitRun(repoRoot, "worktree", "remove", "--force", wtDir); err != nil {
				return fmt.Errorf("git worktree remove: %w", err)
			}
		} else if removedDir {
			if err := GitRun(repoRoot, "worktree", "prune"); err != nil {
				return fmt.Errorf("git worktree prune: %w", err)
			}
		}

		branch := "wt/" + taskID
		if err := GitRun(repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
			if err := GitRun(repoRoot, "branch", "-D", branch); err != nil {
				return fmt.Errorf("git branch -D %s: %w", branch, err)
			}
		}
		return nil
	}(); err != nil {
		return err
	}

	if onClean != nil {
		onClean(taskID)
	}
	return nil
}

// PruneStaleWorktrees removes DONE task worktrees, orphan .worktrees/* entries, and stale wt/* branches.
func PruneStaleWorktrees(repoRoot string, planLoaded bool, activeTasks map[string]bool, doneTasks []string, onClean func(string), onCleanLogsOnly func(string)) error {
	pruned := 0
	for _, id := range doneTasks {
		wtDir := filepath.Join(repoRoot, ".worktrees", id)
		branch := "wt/" + id
		_, dirErr := os.Stat(wtDir)
		branchErr := GitRun(repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
		if dirErr == nil || branchErr == nil {
			if err := CleanWorktree(repoRoot, id, onClean); err != nil {
				return fmt.Errorf("prune DONE task %s: %w", id, err)
			}
			fmt.Printf("[PRUNE] cleaned DONE task %s\n", id)
			pruned++
		} else if onCleanLogsOnly != nil {
			onCleanLogsOnly(id)
		}
	}

	if planLoaded {
		wtRoot := filepath.Join(repoRoot, ".worktrees")
		if entries, err := os.ReadDir(wtRoot); err == nil {
			for _, e := range entries {
				name := e.Name()
				if activeTasks[name] {
					continue
				}
				orphanDir := filepath.Join(wtRoot, name)
				if _, gitErr := os.Stat(filepath.Join(orphanDir, ".git")); gitErr == nil {
					if err := CleanWorktree(repoRoot, name, onClean); err != nil {
						return fmt.Errorf("prune orphan worktree %s: %w", name, err)
					}
				}
				if _, statErr := os.Lstat(orphanDir); statErr == nil {
					if err := os.RemoveAll(orphanDir); err != nil {
						return fmt.Errorf("remove orphan dir %s: %w", orphanDir, err)
					}
				}
				branch := "wt/" + name
				if err := GitRun(repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
					if err := GitRun(repoRoot, "branch", "-D", branch); err != nil {
						return fmt.Errorf("git branch -D %s: %w", branch, err)
					}
				}
				if onCleanLogsOnly != nil {
					onCleanLogsOnly(name)
				}
				fmt.Printf("[PRUNE] removed orphan worktree %s\n", name)
				pruned++
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read .worktrees: %w", err)
		}

		logsDir := filepath.Join(repoRoot, ".agents", "logs")
		if logEntries, err := os.ReadDir(logsDir); err == nil {
			for _, e := range logEntries {
				if e.IsDir() {
					continue
				}
				name := e.Name()
				var taskID string
				switch {
				case strings.HasSuffix(name, ".log.1"):
					taskID = strings.TrimSuffix(name, ".log.1")
				case strings.HasSuffix(name, ".log"):
					taskID = strings.TrimSuffix(name, ".log")
				default:
					continue
				}
				if !activeTasks[taskID] {
					_ = os.Remove(filepath.Join(logsDir, name))
				}
			}
		}
	}

	if err := GitRun(repoRoot, "worktree", "prune"); err != nil {
		return fmt.Errorf("git worktree prune: %w", err)
	}
	fmt.Printf("Pruned %d stale worktree(s).\n", pruned)
	return nil
}

// AutoRebaseWorktreeIfStale rebases a clean worktree onto repoRoot HEAD if strictly behind.
func AutoRebaseWorktreeIfStale(repoRoot, wtDir string) {
	if HasUncommittedWorktreeChanges(wtDir) {
		return
	}
	repoHeadOut, err := GitOutput(repoRoot, "rev-parse", "HEAD")
	if err != nil {
		return
	}
	repoHead := strings.TrimSpace(repoHeadOut)
	wtHeadOut, err := GitOutput(wtDir, "rev-parse", "HEAD")
	if err != nil {
		return
	}
	wtHead := strings.TrimSpace(wtHeadOut)
	if repoHead == "" || wtHead == "" || repoHead == wtHead {
		return
	}
	if err := GitRun(wtDir, "merge-base", "--is-ancestor", wtHead, repoHead); err == nil {
		if rebErr := GitRun(wtDir, "rebase", repoHead); rebErr != nil {
			_ = GitRun(wtDir, "rebase", "--abort")
			short := repoHead
			if len(short) > 8 {
				short = short[:8]
			}
			fmt.Fprintf(os.Stderr, "[WARN] auto-rebase of %s onto %s failed (aborted): %v\n", wtDir, short, rebErr)
		}
	}
}

// ProbeGoEmbedWarnings scans Go files for //go:embed paths that are gitignored and missing from copies.
func ProbeGoEmbedWarnings(repoRoot string, copies []string) []string {
	var warnings []string
	seenWarn := make(map[string]bool)

	_ = filepath.WalkDir(repoRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == ".worktrees" || name == "vendor" || name == "node_modules" {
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
		relGo, _ := filepath.Rel(repoRoot, p)
		relGo = filepath.ToSlash(relGo)
		pkgDir := filepath.Dir(p)

		scanner := bufio.NewScanner(bytes.NewReader(data))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if !strings.HasPrefix(line, "//go:embed ") && !strings.HasPrefix(line, "//go:embed\t") {
				continue
			}
			spec := strings.TrimSpace(strings.TrimPrefix(line, "//go:embed"))
			for _, tok := range strings.Fields(spec) {
				pat := strings.Trim(tok, `"`)
				pat = strings.TrimPrefix(pat, "all:")
				if pat == "" {
					continue
				}
				matches, globErr := filepath.Glob(filepath.Join(pkgDir, filepath.FromSlash(pat)))
				if globErr != nil || len(matches) == 0 {
					continue
				}
				for _, m := range matches {
					relMatch, rErr := filepath.Rel(repoRoot, m)
					if rErr != nil {
						continue
					}
					relMatch = NormalizeRelPath(filepath.ToSlash(relMatch))
					if IsCoveredByWorktreeCopies(relMatch, copies) {
						continue
					}
					if GitRun(repoRoot, "check-ignore", "-q", relMatch) == nil {
						key := relGo + ":" + relMatch
						if !seenWarn[key] {
							seenWarn[key] = true
							warnings = append(warnings, fmt.Sprintf("[WARN] Go //go:embed %q in %s matches gitignored path %q not listed in worktree_copies", pat, relGo, relMatch))
						}
					}
				}
			}
		}
		return nil
	})
	return warnings
}

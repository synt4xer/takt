package vcs

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func initVCSTestRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	for _, args := range [][]string{
		{"git", "-C", repo, "init"},
		{"git", "-C", repo, "config", "user.email", "test@example.com"},
		{"git", "-C", repo, "config", "user.name", "Test User"},
	} {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v (%s)", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write base.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".agents/\n.worktrees/\ndist/\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	for _, args := range [][]string{
		{"git", "-C", repo, "add", "base.txt", ".gitignore"},
		{"git", "-C", repo, "commit", "-m", "init"},
	} {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v (%s)", args, err, string(out))
		}
	}
	return repo
}

func TestIsNonCodeFile_TableDriven(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"README.md", true},
		{"docs/guide.markdown", true},
		{"notes.txt", true},
		{"PLAN.json", true},
		{"config.yaml", true},
		{"config.yml", true},
		{"Cargo.toml", true},
		{"data.csv", true},
		{"main.go", false},
		{"app.ts", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsNonCodeFile(tc.path); got != tc.want {
			t.Errorf("IsNonCodeFile(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestIsCoveredByWorktreeCopies_TableDriven(t *testing.T) {
	copies := []string{"dist", "web/public"}
	cases := []struct {
		relPath string
		want    bool
	}{
		{"dist", true},
		{"dist/app.js", true},
		{"web/public/logo.png", true},
		{"dist2/app.js", false},
		{"src/main.go", false},
	}
	for _, tc := range cases {
		if got := IsCoveredByWorktreeCopies(tc.relPath, copies); got != tc.want {
			t.Errorf("IsCoveredByWorktreeCopies(%q) = %v, want %v", tc.relPath, got, tc.want)
		}
	}
}

func TestCurrentHead(t *testing.T) {
	repo := initVCSTestRepo(t)
	if head := CurrentHead(repo); head == "" {
		t.Fatal("expected non-empty CurrentHead for initialized git repo")
	}
	if head := CurrentHead(t.TempDir()); head != "" {
		t.Fatalf("expected empty CurrentHead for non-git dir, got %q", head)
	}
}

func TestAcquireOrchestratorLock(t *testing.T) {
	repo := t.TempDir()
	unlock, err := AcquireOrchestratorLock(repo)
	if err != nil {
		t.Fatalf("AcquireOrchestratorLock: %v", err)
	}
	if _, err := AcquireOrchestratorLock(repo); err == nil {
		t.Fatal("expected second AcquireOrchestratorLock to fail while lock is held")
	}
	unlock()

	unlock2, err := AcquireOrchestratorLock(repo)
	if err != nil {
		t.Fatalf("AcquireOrchestratorLock after unlock: %v", err)
	}
	unlock2()
}

func TestInspectWorktreeChanges_TableDriven(t *testing.T) {
	t.Run("zero changes returns error", func(t *testing.T) {
		repo := initVCSTestRepo(t)
		_, _, err := InspectWorktreeChanges(repo, []string{"base.txt"})
		if err == nil || !strings.Contains(err.Error(), "zero writable changes") {
			t.Fatalf("expected zero writable changes error, got %v", err)
		}
	})

	t.Run("in-scope modification and deletion succeed", func(t *testing.T) {
		repo := initVCSTestRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "allowed.txt"), []byte("new\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(repo, "base.txt")); err != nil {
			t.Fatal(err)
		}
		changed, deleted, err := InspectWorktreeChanges(repo, []string{"allowed.txt", "base.txt"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(changed) != 2 || !deleted["base.txt"] {
			t.Fatalf("unexpected changed=%v deleted=%v", changed, deleted)
		}
	})

	t.Run("out-of-scope modification returns error", func(t *testing.T) {
		repo := initVCSTestRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "secret.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := InspectWorktreeChanges(repo, []string{"allowed.txt"})
		if err == nil || !strings.Contains(err.Error(), "out-of-scope") {
			t.Fatalf("expected out-of-scope error, got %v", err)
		}
	})
}

func TestIntegrateAndPruneStaleWorktrees(t *testing.T) {
	repo := initVCSTestRepo(t)
	wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T1"})
	if err != nil {
		t.Fatalf("PrepareWorktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "feature.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var cleaned []string
	hash, err := IntegrateWorktree(repo, wtDir, "T1", "feat: add feature", []string{"feature.txt"}, func(id string) {
		cleaned = append(cleaned, id)
	})
	if err != nil {
		t.Fatalf("IntegrateWorktree: %v", err)
	}
	if hash == "" || len(cleaned) != 1 || cleaned[0] != "T1" {
		t.Fatalf("unexpected integrate result hash=%q cleaned=%v", hash, cleaned)
	}
	if _, err := os.Stat(filepath.Join(repo, "feature.txt")); err != nil {
		t.Fatalf("expected feature.txt in repo: %v", err)
	}

	// Create another worktree and prune it as DONE + orphan directory
	wt2, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T2"})
	if err != nil {
		t.Fatalf("PrepareWorktree T2: %v", err)
	}
	if _, err := os.Stat(wt2); err != nil {
		t.Fatal(err)
	}
	orphanDir := filepath.Join(repo, ".worktrees", "ORPHAN")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var logsOnly []string
	err = PruneStaleWorktrees(repo, true, map[string]bool{}, []string{"T2", "T3"}, func(id string) {}, func(id string) {
		logsOnly = append(logsOnly, id)
	})
	if err != nil {
		t.Fatalf("PruneStaleWorktrees: %v", err)
	}
	if _, err := os.Stat(wt2); !os.IsNotExist(err) {
		t.Fatalf("expected T2 worktree removed")
	}
	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Fatalf("expected orphan dir removed")
	}
	if len(logsOnly) != 2 || logsOnly[0] != "T3" || logsOnly[1] != "ORPHAN" {
		t.Fatalf("expected T3 and ORPHAN logsOnly callbacks, got %v", logsOnly)
	}
}

func TestMergeWorktreeWithResolver_Conflict(t *testing.T) {
	repo := initVCSTestRepo(t)
	wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "TC"})
	if err != nil {
		t.Fatalf("PrepareWorktree: %v", err)
	}
	// Modify base.txt in worktree and commit
	if err := os.WriteFile(filepath.Join(wtDir, "base.txt"), []byte("from-wt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtHead, err := CommitWorktree(repo, wtDir, "TC", "wt change", []string{"base.txt"})
	if err != nil {
		t.Fatalf("CommitWorktree: %v", err)
	}
	// Modify base.txt on main and commit to force conflict
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("from-main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := GitRun(repo, "add", "base.txt"); err != nil {
		t.Fatal(err)
	}
	if err := GitRun(repo, "commit", "-m", "main change"); err != nil {
		t.Fatal(err)
	}

	resolvedCalled := false
	shortHash, err := MergeWorktreeWithResolver(repo, "TC", wtHead, func(conflictedFiles []string) error {
		resolvedCalled = true
		if len(conflictedFiles) != 1 || conflictedFiles[0] != "base.txt" {
			t.Fatalf("unexpected conflicted files: %v", conflictedFiles)
		}
		if !hasConflictMarkers(filepath.Join(repo, "base.txt")) {
			t.Fatal("expected conflict markers in base.txt")
		}
		return os.WriteFile(filepath.Join(repo, "base.txt"), []byte("resolved\n"), 0o644)
	})
	if err != nil {
		t.Fatalf("MergeWorktreeWithResolver: %v", err)
	}
	if !resolvedCalled || shortHash == "" {
		t.Fatalf("expected resolver called and shortHash non-empty, got called=%v hash=%q", resolvedCalled, shortHash)
	}
	_ = CleanWorktree(repo, "TC", nil)
}

func TestProbeGoEmbedWarnings(t *testing.T) {
	repo := initVCSTestRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "dist", "bundle.js"), []byte("console.log(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "embed.go"), []byte("package main\n//go:embed dist/bundle.js\nvar x string\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	warns := ProbeGoEmbedWarnings(repo, nil)
	if len(warns) != 1 || !strings.Contains(warns[0], "dist/bundle.js") {
		t.Fatalf("expected 1 embed warning for dist/bundle.js, got %v", warns)
	}
	if covered := ProbeGoEmbedWarnings(repo, []string{"dist"}); len(covered) != 0 {
		t.Fatalf("expected 0 warnings when dist is in worktree_copies, got %v", covered)
	}
}

func TestCleanWorktreeWithLockConcurrent(t *testing.T) {
	repo := initVCSTestRepo(t)
	var gitLock sync.Mutex
	ids := []string{"C1", "C2", "C3"}
	for _, id := range ids {
		if _, err := PrepareWorktree(repo, WorktreeOptions{TaskID: id, GitLock: &gitLock}); err != nil {
			t.Fatalf("PrepareWorktree %s: %v", id, err)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(ids))
	cleaned := make(chan string, len(ids))
	for _, id := range ids {
		wg.Add(1)
		go func(taskID string) {
			defer wg.Done()
			if err := CleanWorktreeWithLock(repo, taskID, &gitLock, func(s string) {
				cleaned <- s
			}); err != nil {
				errs <- err
			}
		}(id)
	}
	wg.Wait()
	close(errs)
	close(cleaned)

	for err := range errs {
		t.Fatalf("CleanWorktreeWithLock failed: %v", err)
	}
	var count int
	for range cleaned {
		count++
	}
	if count != len(ids) {
		t.Fatalf("expected %d onClean callbacks, got %d", len(ids), count)
	}
	for _, id := range ids {
		if _, err := os.Stat(filepath.Join(repo, ".worktrees", id)); !os.IsNotExist(err) {
			t.Fatalf("expected .worktrees/%s removed, stat err=%v", id, err)
		}
		if err := GitRun(repo, "show-ref", "--verify", "--quiet", "refs/heads/wt/"+id); err == nil {
			t.Fatalf("expected branch wt/%s deleted", id)
		}
	}
}

func TestCloneOrCopyPath(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src-dir")
	if err := os.MkdirAll(filepath.Join(srcDir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "nested", "data.txt"), []byte("hello cache"), 0o644); err != nil {
		t.Fatal(err)
	}

	dstDir := filepath.Join(tmp, "dst-dir")
	if err := cloneOrCopyPath(srcDir, dstDir); err != nil {
		t.Fatalf("cloneOrCopyPath dir failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "nested", "data.txt"))
	if err != nil || string(got) != "hello cache" {
		t.Fatalf("unexpected copied content: %q (err=%v)", string(got), err)
	}

	if err := cloneOrCopyPath(filepath.Join(tmp, "does-not-exist"), filepath.Join(tmp, "unused")); err == nil {
		t.Fatal("expected error for missing source path")
	}
}

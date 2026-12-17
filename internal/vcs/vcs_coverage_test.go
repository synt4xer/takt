package vcs

import (
	"bytes"
	"fmt"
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

func TestMergeWorktreeWithResolver_TableDriven(t *testing.T) {
	const wtHead = "deadbeef"
	type testCase struct {
		name           string
		ffOnlyErr      error
		cherryPickErr  error
		conflicts      []string
		remaining      []string
		resolver       func([]string) error
		markers        bool
		addErr         error
		continueErr    error
		revParseErr    error
		wantHash       string
		wantErr        string
		wantAbort      bool
		wantContinue   bool
		wantConflictN  int
		wantResolveFor []string
	}
	resolveOK := func([]string) error { return nil }
	cases := []testCase{
		{
			name:     "ff-only merge succeeds",
			wantHash: "abc1234",
		},
		{
			name:        "rev-parse failure propagates",
			revParseErr: fmt.Errorf("rev failed"),
			wantErr:     "rev-parse integrated HEAD",
		},
		{
			name:          "cherry-pick succeeds without conflict",
			ffOnlyErr:     fmt.Errorf("not fast forward"),
			cherryPickErr: nil,
			wantHash:      "abc1234",
		},
		{
			name:          "both merges fail with no conflicts",
			ffOnlyErr:     fmt.Errorf("not fast forward"),
			cherryPickErr: fmt.Errorf("cherry-pick failed"),
			wantErr:       "merge --ff-only failed",
			wantAbort:     true,
			wantConflictN: 1,
		},
		{
			name:          "nil resolver with conflicts aborts",
			ffOnlyErr:     fmt.Errorf("not fast forward"),
			cherryPickErr: fmt.Errorf("cherry-pick failed"),
			conflicts:     []string{"base.txt"},
			wantErr:       "merge --ff-only failed",
			wantAbort:     true,
			wantConflictN: 1,
		},
		{
			name:          "failing resolver aborts",
			ffOnlyErr:     fmt.Errorf("not fast forward"),
			cherryPickErr: fmt.Errorf("cherry-pick failed"),
			conflicts:     []string{"base.txt"},
			resolver: func([]string) error {
				return fmt.Errorf("semantic resolver failed")
			},
			wantErr:        "semantic conflict resolution failed",
			wantAbort:      true,
			wantConflictN:  1,
			wantResolveFor: []string{"base.txt"},
		},
		{
			name:           "remaining conflict markers rejected",
			ffOnlyErr:      fmt.Errorf("not fast forward"),
			cherryPickErr:  fmt.Errorf("cherry-pick failed"),
			conflicts:      []string{"base.txt"},
			resolver:       resolveOK,
			markers:        true,
			wantErr:        "conflict markers remain in base.txt",
			wantAbort:      true,
			wantConflictN:  1,
			wantResolveFor: []string{"base.txt"},
		},
		{
			name:           "staging resolved conflicts failure aborts",
			ffOnlyErr:      fmt.Errorf("not fast forward"),
			cherryPickErr:  fmt.Errorf("cherry-pick failed"),
			conflicts:      []string{"base.txt"},
			resolver:       resolveOK,
			addErr:         fmt.Errorf("add failed"),
			wantErr:        "stage resolved conflicts",
			wantAbort:      true,
			wantConflictN:  1,
			wantResolveFor: []string{"base.txt"},
		},
		{
			name:           "remaining unresolved files rejected",
			ffOnlyErr:      fmt.Errorf("not fast forward"),
			cherryPickErr:  fmt.Errorf("cherry-pick failed"),
			conflicts:      []string{"base.txt"},
			resolver:       resolveOK,
			remaining:      []string{"nested/c.txt"},
			wantErr:        "unresolved files remain: nested/c.txt",
			wantAbort:      true,
			wantConflictN:  2,
			wantResolveFor: []string{"base.txt"},
		},
		{
			name:           "continue cherry-pick failure aborts",
			ffOnlyErr:      fmt.Errorf("not fast forward"),
			cherryPickErr:  fmt.Errorf("cherry-pick failed"),
			conflicts:      []string{"base.txt"},
			resolver:       resolveOK,
			continueErr:    fmt.Errorf("cherry-pick --continue failed"),
			wantErr:        "cherry-pick --continue failed",
			wantAbort:      true,
			wantContinue:   true,
			wantConflictN:  2,
			wantResolveFor: []string{"base.txt"},
		},
		{
			name:           "successful conflict resolution completes cherry-pick",
			ffOnlyErr:      fmt.Errorf("not fast forward"),
			cherryPickErr:  fmt.Errorf("cherry-pick failed"),
			conflicts:      []string{"base.txt"},
			resolver:       resolveOK,
			wantHash:       "abc1234",
			wantContinue:   true,
			wantConflictN:  2,
			wantResolveFor: []string{"base.txt"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var aborted, continued bool
			var conflictCalls int
			var resolvedFor []string
			ops := mergeOps{
				git: func(dir string, args ...string) (string, error) {
					key := strings.Join(args, " ")
					switch {
					case key == "merge --ff-only wt/TASK":
						return "", tc.ffOnlyErr
					case key == "cherry-pick "+wtHead:
						return "", tc.cherryPickErr
					case key == "cherry-pick --abort":
						aborted = true
						return "", nil
					case key == "rev-parse --short HEAD":
						if tc.revParseErr != nil {
							return "", tc.revParseErr
						}
						return "abc1234\n", nil
					case len(args) > 0 && args[0] == "add":
						return "", tc.addErr
					default:
						return "", fmt.Errorf("unexpected git call: %s", key)
					}
				},
				listConflicted: func(string) []string {
					conflictCalls++
					if conflictCalls == 1 {
						return tc.conflicts
					}
					return tc.remaining
				},
				hasMarkers: func(string) bool {
					return tc.markers
				},
				continuePick: func(string) error {
					continued = true
					return tc.continueErr
				},
			}
			var resolver func([]string) error
			if tc.resolver != nil {
				resolver = func(files []string) error {
					resolvedFor = append(resolvedFor, files...)
					return tc.resolver(files)
				}
			}
			hash, err := mergeWorktreeWithResolverWith("/repo", "TASK", wtHead, resolver, ops)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
			} else {
				if err != nil {
					t.Fatalf("MergeWorktreeWithResolver: %v", err)
				}
				if hash != tc.wantHash {
					t.Fatalf("hash = %q, want %q", hash, tc.wantHash)
				}
			}
			if aborted != tc.wantAbort {
				t.Fatalf("aborted = %v, want %v", aborted, tc.wantAbort)
			}
			if continued != tc.wantContinue {
				t.Fatalf("continued = %v, want %v", continued, tc.wantContinue)
			}
			if conflictCalls != tc.wantConflictN {
				t.Fatalf("listConflicted calls = %d, want %d", conflictCalls, tc.wantConflictN)
			}
			if got, want := strings.Join(resolvedFor, ","), strings.Join(tc.wantResolveFor, ","); got != want {
				t.Fatalf("resolver files = %q, want %q", got, want)
			}
		})
	}
}

func TestPruneStaleWorktrees_TableDriven(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "cleans branch-only done task, missing done task, and logs",
			run: func(t *testing.T) {
				repo := initVCSTestRepo(t)
				if err := GitRun(repo, "branch", "wt/BRANCHONLY"); err != nil {
					t.Fatal(err)
				}
				logsDir := filepath.Join(repo, ".agents", "logs")
				if err := os.MkdirAll(filepath.Join(logsDir, "subdir"), 0o755); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"active.log", "done.log", "orphan.log.1", "ignore.txt"} {
					if err := os.WriteFile(filepath.Join(logsDir, name), []byte("log\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				var buf bytes.Buffer
				var cleaned, logsOnly []string
				err := pruneStaleWorktrees(repo, true, map[string]bool{"active": true},
					[]string{"BRANCHONLY", "MISSING"},
					func(id string) { cleaned = append(cleaned, id) },
					func(id string) { logsOnly = append(logsOnly, id) },
					&buf)
				if err != nil {
					t.Fatalf("pruneStaleWorktrees: %v", err)
				}
				if strings.Join(cleaned, ",") != "BRANCHONLY" {
					t.Fatalf("cleaned = %v, want [BRANCHONLY]", cleaned)
				}
				if strings.Join(logsOnly, ",") != "MISSING" {
					t.Fatalf("logsOnly = %v, want [MISSING]", logsOnly)
				}
				if err := GitRun(repo, "show-ref", "--verify", "--quiet", "refs/heads/wt/BRANCHONLY"); err == nil {
					t.Fatal("expected wt/BRANCHONLY branch deleted")
				}
				for name, wantExists := range map[string]bool{
					"active.log": true, "done.log": false, "orphan.log.1": false, "ignore.txt": true, "subdir": true,
				} {
					_, statErr := os.Stat(filepath.Join(logsDir, name))
					if exists := statErr == nil; exists != wantExists {
						t.Fatalf("log %s exists=%v, want %v (err=%v)", name, exists, wantExists, statErr)
					}
				}
				if !strings.Contains(buf.String(), "cleaned DONE task BRANCHONLY") {
					t.Fatalf("missing done task output: %s", buf.String())
				}
			},
		},
		{
			name: "removes active-safe orphans and cleans real orphan worktree",
			run: func(t *testing.T) {
				repo := initVCSTestRepo(t)
				if _, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T_ACTIVE"}); err != nil {
					t.Fatal(err)
				}
				if _, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "ORPHAN_REAL"}); err != nil {
					t.Fatal(err)
				}
				if err := GitRun(repo, "branch", "wt/ORPHAN_BRANCH", "HEAD"); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(repo, ".worktrees", "ORPHAN_BRANCH"), 0o755); err != nil {
					t.Fatal(err)
				}
				var buf bytes.Buffer
				var cleaned, logsOnly []string
				err := pruneStaleWorktrees(repo, true, map[string]bool{"T_ACTIVE": true}, nil,
					func(id string) { cleaned = append(cleaned, id) },
					func(id string) { logsOnly = append(logsOnly, id) },
					&buf)
				if err != nil {
					t.Fatalf("pruneStaleWorktrees: %v", err)
				}
				if strings.Join(cleaned, ",") != "ORPHAN_REAL" {
					t.Fatalf("cleaned = %v, want [ORPHAN_REAL]", cleaned)
				}
				if strings.Join(logsOnly, ",") != "ORPHAN_BRANCH,ORPHAN_REAL" {
					t.Fatalf("logsOnly = %v, want sorted orphans", logsOnly)
				}
				if _, err := os.Stat(filepath.Join(repo, ".worktrees", "T_ACTIVE")); err != nil {
					t.Fatalf("expected active worktree preserved: %v", err)
				}
				for _, id := range []string{"ORPHAN_REAL", "ORPHAN_BRANCH"} {
					if _, err := os.Stat(filepath.Join(repo, ".worktrees", id)); !os.IsNotExist(err) {
						t.Fatalf("expected orphan dir %s removed, err=%v", id, err)
					}
					if err := GitRun(repo, "show-ref", "--verify", "--quiet", "refs/heads/wt/"+id); err == nil {
						t.Fatalf("expected orphan branch wt/%s deleted", id)
					}
				}
				if !strings.Contains(buf.String(), "Pruned 2 stale worktree(s).") {
					t.Fatalf("unexpected output: %s", buf.String())
				}
			},
		},
		{
			name: "plan not loaded skips orphan and log cleanup",
			run: func(t *testing.T) {
				repo := initVCSTestRepo(t)
				orphan := filepath.Join(repo, ".worktrees", "ORPHAN_KEEP")
				if err := os.MkdirAll(orphan, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := GitRun(repo, "branch", "wt/ORPHAN_KEEP", "HEAD"); err != nil {
					t.Fatal(err)
				}
				logsDir := filepath.Join(repo, ".agents", "logs")
				if err := os.MkdirAll(logsDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(logsDir, "keep.log"), []byte("log\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				var buf bytes.Buffer
				if err := pruneStaleWorktrees(repo, false, nil, nil, nil, nil, &buf); err != nil {
					t.Fatalf("pruneStaleWorktrees: %v", err)
				}
				if _, err := os.Stat(orphan); err != nil {
					t.Fatalf("expected orphan preserved when plan not loaded: %v", err)
				}
				if err := GitRun(repo, "show-ref", "--verify", "--quiet", "refs/heads/wt/ORPHAN_KEEP"); err != nil {
					t.Fatalf("expected orphan branch preserved: %v", err)
				}
				if _, err := os.Stat(filepath.Join(logsDir, "keep.log")); err != nil {
					t.Fatalf("expected log preserved when plan not loaded: %v", err)
				}
				if !strings.Contains(buf.String(), "Pruned 0 stale worktree(s).") {
					t.Fatalf("unexpected output: %s", buf.String())
				}
			},
		},
		{
			name: "read worktrees error propagates",
			run: func(t *testing.T) {
				repo := initVCSTestRepo(t)
				if err := os.Symlink(".worktrees", filepath.Join(repo, ".worktrees")); err != nil {
					t.Fatal(err)
				}
				var buf bytes.Buffer
				err := pruneStaleWorktrees(repo, true, map[string]bool{}, nil, nil, nil, &buf)
				if err == nil || !strings.Contains(err.Error(), "read .worktrees") {
					t.Fatalf("expected read .worktrees error, got %v", err)
				}
			},
		},
		{
			name: "git worktree prune failure propagates",
			run: func(t *testing.T) {
				var buf bytes.Buffer
				err := pruneStaleWorktrees(t.TempDir(), false, nil, nil, nil, nil, &buf)
				if err == nil || !strings.Contains(err.Error(), "git worktree prune") {
					t.Fatalf("expected git worktree prune error, got %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

func TestCopyPathRecursiveDepth_TableDriven(t *testing.T) {
	resolved := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	type fixture struct {
		src, dst, root string
		info           os.FileInfo
		depth          int
		errWant        string
		verify         func(t *testing.T, dst string)
	}
	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{
			name: "max depth exceeded",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				src := filepath.Join(root, "file.txt")
				if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(src)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{src: src, dst: filepath.Join(root, "dst"), root: resolved(root), info: info, depth: maxCopyDepth + 1, errWant: "exceeded max depth"}
			},
		},
		{
			name: "broken symlink returns resolve error",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				sub := filepath.Join(root, "sub")
				if err := os.MkdirAll(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(sub, "missing.txt"), filepath.Join(sub, "broken.txt")); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(sub)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{src: sub, dst: filepath.Join(root, "dst"), root: resolved(sub), info: info, errWant: "resolve symlink"}
			},
		},
		{
			name: "symlink escaping root rejected",
			setup: func(t *testing.T) fixture {
				outside := filepath.Join(t.TempDir(), "secret.txt")
				if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
					t.Fatal(err)
				}
				root := t.TempDir()
				sub := filepath.Join(root, "sub")
				if err := os.MkdirAll(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(sub, "escape.txt")); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(sub)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{src: sub, dst: filepath.Join(root, "dst"), root: resolved(sub), info: info, errWant: "escapes repository boundary"}
			},
		},
		{
			name: "symlink inside root is followed",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				sub := filepath.Join(root, "sub")
				if err := os.MkdirAll(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(sub, "target.txt")
				if err := os.WriteFile(target, []byte("inside-target"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(sub, "link.txt")); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(sub)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{
					src: sub, dst: filepath.Join(root, "dst"), root: resolved(sub), info: info,
					verify: func(t *testing.T, dst string) {
						data, err := os.ReadFile(filepath.Join(dst, "link.txt"))
						if err != nil || string(data) != "inside-target" {
							t.Fatalf("link.txt = %q err=%v", string(data), err)
						}
					},
				}
			},
		},
		{
			name: "directory replaces blocking file at destination",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				src := filepath.Join(root, "src")
				if err := os.MkdirAll(src, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(src, "app.txt"), []byte("app"), 0o644); err != nil {
					t.Fatal(err)
				}
				dst := filepath.Join(root, "dst")
				if err := os.WriteFile(dst, []byte("blocking"), 0o644); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(src)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{
					src: src, dst: dst, root: resolved(src), info: info,
					verify: func(t *testing.T, dst string) {
						di, err := os.Stat(dst)
						if err != nil || !di.IsDir() {
							t.Fatalf("expected dst directory, info=%v err=%v", di, err)
						}
						data, err := os.ReadFile(filepath.Join(dst, "app.txt"))
						if err != nil || string(data) != "app" {
							t.Fatalf("app.txt = %q err=%v", string(data), err)
						}
					},
				}
			},
		},
		{
			name: "existing destination file is skipped",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				src := filepath.Join(root, "src.txt")
				if err := os.WriteFile(src, []byte("new"), 0o644); err != nil {
					t.Fatal(err)
				}
				dst := filepath.Join(root, "dst.txt")
				if err := os.WriteFile(dst, []byte("old"), 0o644); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(src)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{
					src: src, dst: dst, root: resolved(root), info: info,
					verify: func(t *testing.T, dst string) {
						data, err := os.ReadFile(dst)
						if err != nil || string(data) != "old" {
							t.Fatalf("expected existing file preserved, got %q err=%v", string(data), err)
						}
					},
				}
			},
		},
		{
			name: "nested destination parents are created",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				src := filepath.Join(root, "file.txt")
				if err := os.WriteFile(src, []byte("nested"), 0o644); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(src)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{
					src: src, dst: filepath.Join(root, "new", "sub", "out.txt"), root: resolved(root), info: info,
					verify: func(t *testing.T, dst string) {
						data, err := os.ReadFile(dst)
						if err != nil || string(data) != "nested" {
							t.Fatalf("nested file = %q err=%v", string(data), err)
						}
					},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := tc.setup(t)
			err := copyPathRecursiveDepth(fx.src, fx.dst, fx.info, fx.depth, fx.root)
			if fx.errWant != "" {
				if err == nil || !strings.Contains(err.Error(), fx.errWant) {
					t.Fatalf("expected error containing %q, got %v", fx.errWant, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("copyPathRecursiveDepth: %v", err)
			}
			if fx.verify != nil {
				fx.verify(t, fx.dst)
			}
		})
	}
}

func TestCloneOrCopyPath_TableDriven(t *testing.T) {
	type testCase struct {
		name    string
		setup   func(t *testing.T) (src, dst string)
		wantErr bool
		verify  func(t *testing.T, dst string)
	}
	writeDir := func(t *testing.T, root, name string) string {
		src := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(src, "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "nested", "data.txt"), []byte("hello cache"), 0o644); err != nil {
			t.Fatal(err)
		}
		return src
	}
	cases := []testCase{
		{
			name: "copies directory",
			setup: func(t *testing.T) (string, string) {
				root := t.TempDir()
				return writeDir(t, root, "src-dir"), filepath.Join(root, "dst-dir")
			},
			verify: func(t *testing.T, dst string) {
				data, err := os.ReadFile(filepath.Join(dst, "nested", "data.txt"))
				if err != nil || string(data) != "hello cache" {
					t.Fatalf("copied content = %q err=%v", string(data), err)
				}
			},
		},
		{
			name: "copies file",
			setup: func(t *testing.T) (string, string) {
				root := t.TempDir()
				src := filepath.Join(root, "src.txt")
				if err := os.WriteFile(src, []byte("file cache"), 0o644); err != nil {
					t.Fatal(err)
				}
				return src, filepath.Join(root, "dst.txt")
			},
			verify: func(t *testing.T, dst string) {
				data, err := os.ReadFile(dst)
				if err != nil || string(data) != "file cache" {
					t.Fatalf("copied content = %q err=%v", string(data), err)
				}
			},
		},
		{
			name: "falls back to recursive copy when parent missing",
			setup: func(t *testing.T) (string, string) {
				root := t.TempDir()
				return writeDir(t, root, "src-fallback"), filepath.Join(root, "missing-parent", "dst-fallback")
			},
			verify: func(t *testing.T, dst string) {
				data, err := os.ReadFile(filepath.Join(dst, "nested", "data.txt"))
				if err != nil || string(data) != "hello cache" {
					t.Fatalf("fallback copied content = %q err=%v", string(data), err)
				}
			},
		},
		{
			name: "file fallback creates missing parent",
			setup: func(t *testing.T) (string, string) {
				root := t.TempDir()
				src := filepath.Join(root, "src-file-fallback.txt")
				if err := os.WriteFile(src, []byte("file fallback"), 0o644); err != nil {
					t.Fatal(err)
				}
				return src, filepath.Join(root, "missing-parent-file", "dst-file-fallback.txt")
			},
			verify: func(t *testing.T, dst string) {
				data, err := os.ReadFile(dst)
				if err != nil || string(data) != "file fallback" {
					t.Fatalf("fallback file content = %q err=%v", string(data), err)
				}
			},
		},
		{
			name: "missing source returns error",
			setup: func(t *testing.T) (string, string) {
				root := t.TempDir()
				return filepath.Join(root, "does-not-exist"), filepath.Join(root, "unused")
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := tc.setup(t)
			err := cloneOrCopyPath(src, dst)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error for missing source path")
				}
				return
			}
			if err != nil {
				t.Fatalf("cloneOrCopyPath: %v", err)
			}
			if tc.verify != nil {
				tc.verify(t, dst)
			}
		})
	}
}

package vcs

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHasConflictMarkers(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{
			name:    "markdown setext underline only",
			content: "Heading\n=======\n\nBody text\n",
			want:    false,
		},
		{
			name:    "standalone markers out of order",
			content: "=======\n>>>>>>> branch\n<<<<<<< HEAD\n",
			want:    false,
		},
		{
			name:    "git conflict block",
			content: "<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> wt/T1\n",
			want:    true,
		},
		{
			name:    "diff3 conflict block",
			content: "<<<<<<< HEAD\nours\n||||||| base\nbase\n=======\ntheirs\n>>>>>>> wt/T1\n",
			want:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "file.txt")
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := hasConflictMarkers(path); got != tc.want {
				t.Fatalf("hasConflictMarkers() = %v, want %v", got, tc.want)
			}
		})
	}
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

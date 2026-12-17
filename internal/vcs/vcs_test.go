package vcs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".worktrees/\n.agents/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".gitignore", "README.md")
	runGit("commit", "-m", "chore: initial commit")
	return repo
}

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

func TestCurrentHead(t *testing.T) {
	repo := initVCSTestRepo(t)
	if head := CurrentHead(repo); head == "" {
		t.Fatal("expected non-empty CurrentHead for initialized git repo")
	}
	if head := CurrentHead(t.TempDir()); head != "" {
		t.Fatalf("expected empty CurrentHead for non-git dir, got %q", head)
	}
}

func TestMatchesAllowlist(t *testing.T) {
	allow := []string{"internal/auth/token.go", "web/components/"}
	cases := []struct {
		path string
		want bool
	}{
		{"internal/auth/token.go", true},
		{"./internal/auth/token.go", true},
		{"web/components/Button.tsx", true},
		{"web/components/nested/Input.tsx", true},
		{"internal/auth/other.go", false},
		{"web/components_extra/File.tsx", false},
		{".agents/PLAN.json", false},
	}
	for _, tc := range cases {
		if got := MatchesAllowlist(tc.path, allow); got != tc.want {
			t.Errorf("MatchesAllowlist(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestParsePorcelainPath(t *testing.T) {
	cases := []struct {
		line string
		want string
	}{
		{" M internal/main.go", "internal/main.go"},
		{"?? web/app.tsx", "web/app.tsx"},
		{"M  \"path with spaces/file.go\"", "path with spaces/file.go"},
		{"R  old/name.go -> new/name.go", "new/name.go"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := ParsePorcelainPath(tc.line); got != tc.want {
			t.Errorf("ParsePorcelainPath(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

func TestCleanupOutOfScopeFiles(t *testing.T) {
	tmp := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		if _, err := GitOutput(tmp, args...); err != nil {
			t.Fatalf("git %v failed: %v", args, err)
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(tmp, "allowed.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "tracked_other.go"), []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "allowed.go", "tracked_other.go")
	runGit("commit", "-m", "init")

	if err := os.WriteFile(filepath.Join(tmp, "allowed.go"), []byte("package p\n// ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "tracked_other.go"), []byte("mutated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "untracked_junk.go"), []byte("junk\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cleaned, err := CleanupOutOfScopeFiles(tmp, []string{"allowed.go"})
	if err != nil {
		t.Fatalf("CleanupOutOfScopeFiles error: %v", err)
	}
	if len(cleaned) != 2 {
		t.Fatalf("expected 2 cleaned files, got %v", cleaned)
	}
	gotTracked, _ := os.ReadFile(filepath.Join(tmp, "tracked_other.go"))
	if string(gotTracked) != "orig\n" {
		t.Fatalf("tracked_other.go = %q, want orig", string(gotTracked))
	}
	if _, err := os.Stat(filepath.Join(tmp, "untracked_junk.go")); !os.IsNotExist(err) {
		t.Fatalf("expected untracked_junk.go to be removed")
	}
	gotAllowed, _ := os.ReadFile(filepath.Join(tmp, "allowed.go"))
	if string(gotAllowed) != "package p\n// ok\n" {
		t.Fatalf("allowed.go should remain modified, got %q", string(gotAllowed))
	}
}

func TestCopyWorktreeAssets(t *testing.T) {
	repo := t.TempDir()
	wt := t.TempDir()

	assetDir := filepath.Join(repo, "web", "dist")
	if err := os.MkdirAll(assetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetDir, "app.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "config.local"), []byte("k=v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "existing.txt"), []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "existing.txt"), []byte("overwrite"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := CopyWorktreeAssets(repo, wt, []string{
		"web/dist",
		"config.local",
		"missing/path",
		"existing.txt",
		"web/dist",
	})
	if err != nil {
		t.Fatalf("CopyWorktreeAssets failed: %v", err)
	}

	gotCSS, err := os.ReadFile(filepath.Join(wt, "web", "dist", "app.css"))
	if err != nil || string(gotCSS) != "body{}" {
		t.Fatalf("copied app.css = %q, err=%v", string(gotCSS), err)
	}
	gotCfg, err := os.ReadFile(filepath.Join(wt, "config.local"))
	if err != nil || string(gotCfg) != "k=v" {
		t.Fatalf("copied config.local = %q, err=%v", string(gotCfg), err)
	}
	gotExisting, _ := os.ReadFile(filepath.Join(wt, "existing.txt"))
	if string(gotExisting) != "keep-me" {
		t.Fatalf("existing.txt = %q, want keep-me", string(gotExisting))
	}

	if err := CopyWorktreeAssets(repo, wt, []string{"../escape"}); err == nil {
		t.Fatalf("expected error for escaping path")
	}
	if err := CopyWorktreeAssets(repo, wt, []string{"/etc/passwd"}); err == nil {
		t.Fatalf("expected error for absolute path")
	}
}

func TestNormalizeAllowlistEntryStripsRange(t *testing.T) {
	allow := []string{"internal/foo.go:240-290", "web/"}
	if got := NormalizeAllowlistEntry("internal/foo.go:240-290"); got != "internal/foo.go" {
		t.Fatalf("NormalizeAllowlistEntry = %q, want internal/foo.go", got)
	}
	if !MatchesAllowlist("internal/foo.go", allow) {
		t.Fatalf("expected internal/foo.go to match allowlist with :start-end")
	}
}

func TestPrepareWorktreeWithSkipWorkerAndDirMerge(t *testing.T) {
	repo := initTestGitRepo(t)
	staticDir := filepath.Join(repo, "web", "static")
	if err := os.MkdirAll(staticDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staticDir, "tracked.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := GitRun(repo, "add", "web/static/tracked.txt"); err != nil {
		t.Fatal(err)
	}
	if err := GitRun(repo, "commit", "-m", "chore: add tracked static file"); err != nil {
		t.Fatal(err)
	}

	opts := WorktreeOptions{
		TaskID:         "T1",
		WorktreeCopies: []string{"web/static"},
		SkipWorker:     false,
	}
	wtDir, err := PrepareWorktree(repo, opts)
	if err != nil {
		t.Fatalf("initial PrepareWorktree failed: %v", err)
	}

	if err := os.WriteFile(filepath.Join(wtDir, "web", "static", "tracked.txt"), []byte("worker-edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "web", "static", "app.css"), []byte("body{color:black}"), 0o644); err != nil {
		t.Fatal(err)
	}

	opts.SkipWorker = true
	if _, err := PrepareWorktree(repo, opts); err != nil {
		t.Fatalf("skipWorker PrepareWorktree failed: %v", err)
	}

	gotCSS, err := os.ReadFile(filepath.Join(wtDir, "web", "static", "app.css"))
	if err != nil || string(gotCSS) != "body{color:black}" {
		t.Fatalf("expected app.css synced into worktree on skip-worker, got %q, err=%v", string(gotCSS), err)
	}
	gotTracked, err := os.ReadFile(filepath.Join(wtDir, "web", "static", "tracked.txt"))
	if err != nil || string(gotTracked) != "worker-edit" {
		t.Fatalf("expected tracked.txt preserved in worktree, got %q, err=%v", string(gotTracked), err)
	}
}

func TestAutoRebaseWorktreeIfStale(t *testing.T) {
	repo := initTestGitRepo(t)
	wtDir := filepath.Join(repo, ".worktrees", "T-REBASE")
	if err := GitRun(repo, "worktree", "add", "-B", "wt/T-REBASE", wtDir, "HEAD"); err != nil {
		t.Fatalf("worktree add: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "upstream.txt"), []byte("new commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := GitRun(repo, "add", "upstream.txt"); err != nil {
		t.Fatal(err)
	}
	if err := GitRun(repo, "commit", "-m", "feat: upstream"); err != nil {
		t.Fatal(err)
	}

	AutoRebaseWorktreeIfStale(repo, wtDir)
	repoHead, _ := GitOutput(repo, "rev-parse", "HEAD")
	wtHead, _ := GitOutput(wtDir, "rev-parse", "HEAD")
	if strings.TrimSpace(repoHead) != strings.TrimSpace(wtHead) {
		t.Fatalf("expected stale worktree to rebase onto HEAD %s, got %s", strings.TrimSpace(repoHead), strings.TrimSpace(wtHead))
	}
}

func TestCopyPathRecursiveSymlinkEscape(t *testing.T) {
	srcRoot := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(srcRoot, "assets")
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
	dst := filepath.Join(t.TempDir(), "dst")
	if err := CopyPathRecursive(sub, dst, info); err == nil || !strings.Contains(err.Error(), "escapes repository boundary") {
		t.Fatalf("expected symlink escape error, got %v", err)
	}
}

func TestPrepareWorktreeRunsSetupCmdConcurrentlyOutsideGitLock(t *testing.T) {
	repo := initTestGitRepo(t)
	syncDir := t.TempDir()
	var gitMu sync.Mutex

	setupFor := func(self, peer string) string {
		selfFile := filepath.Join(syncDir, self)
		peerFile := filepath.Join(syncDir, peer)
		return "touch '" + selfFile + "' && i=0; while [ ! -f '" + peerFile + "' ] && [ $i -lt 200 ]; do sleep 0.01; i=$((i+1)); done; test -f '" + peerFile + "'"
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	tasks := []struct {
		id  string
		cmd string
	}{
		{id: "T-PAR-1", cmd: setupFor("t1", "t2")},
		{id: "T-PAR-2", cmd: setupFor("t2", "t1")},
	}
	for i, tc := range tasks {
		wg.Add(1)
		go func(idx int, taskID, cmd string) {
			defer wg.Done()
			_, errs[idx] = PrepareWorktree(repo, WorktreeOptions{
				TaskID:   taskID,
				SetupCmd: cmd,
				GitLock:  &gitMu,
			})
		}(i, tc.id, tc.cmd)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("PrepareWorktree[%d] failed (SetupCmd likely serialized under GitLock): %v", i, err)
		}
	}
}

func TestCommitAndMergeWorktreeSplit(t *testing.T) {
	repo := initTestGitRepo(t)
	wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-SPLIT-1"})
	if err != nil {
		t.Fatalf("PrepareWorktree: %v", err)
	}

	// Empty changedFiles with no pre-existing commit must fail.
	if _, err := CommitWorktree(repo, wtDir, "T-SPLIT-1", "feat: empty", nil); err == nil {
		t.Fatal("expected CommitWorktree with no changed files or commit to fail")
	}

	target := filepath.Join(wtDir, "split.txt")
	if err := os.WriteFile(target, []byte("hello split\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtHead, err := CommitWorktree(repo, wtDir, "T-SPLIT-1", "feat: add split", []string{"split.txt"})
	if err != nil {
		t.Fatalf("CommitWorktree: %v", err)
	}
	if len(wtHead) < 7 {
		t.Fatalf("expected full wtHead SHA, got %q", wtHead)
	}

	shortHash, err := MergeWorktree(repo, "T-SPLIT-1", wtHead)
	if err != nil {
		t.Fatalf("MergeWorktree: %v", err)
	}
	if shortHash == "" {
		t.Fatal("expected non-empty shortHash")
	}

	cleanedID := ""
	if err := CleanWorktree(repo, "T-SPLIT-1", func(id string) { cleanedID = id }); err != nil {
		t.Fatalf("CleanWorktree: %v", err)
	}
	if cleanedID != "T-SPLIT-1" {
		t.Fatalf("expected onClean for T-SPLIT-1, got %q", cleanedID)
	}
	if _, err := os.Stat(filepath.Join(repo, "split.txt")); err != nil {
		t.Fatalf("expected split.txt merged into repo: %v", err)
	}
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Fatalf("expected worktree dir removed, got err=%v", err)
	}

	// Verify pre-committed worktree fallback (changedFiles == nil, commit already on wt/<id>).
	wtDir2, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-SPLIT-2"})
	if err != nil {
		t.Fatalf("PrepareWorktree 2: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtDir2, "precommitted.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := GitRun(wtDir2, "add", "precommitted.txt"); err != nil {
		t.Fatal(err)
	}
	if err := GitRun(wtDir2, "commit", "-m", "feat: precommitted"); err != nil {
		t.Fatal(err)
	}
	wtHead2, err := CommitWorktree(repo, wtDir2, "T-SPLIT-2", "feat: ignored", nil)
	if err != nil {
		t.Fatalf("CommitWorktree precommitted: %v", err)
	}
	if _, err := MergeWorktree(repo, "T-SPLIT-2", wtHead2); err != nil {
		t.Fatalf("MergeWorktree 2: %v", err)
	}
	if err := CleanWorktree(repo, "T-SPLIT-2", nil); err != nil {
		t.Fatalf("CleanWorktree 2: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "precommitted.txt")); err != nil {
		t.Fatalf("expected precommitted.txt merged into repo: %v", err)
	}
}

func TestPrepareWorktreeSetupCmdSanitizesEnvAndHonorsContext(t *testing.T) {
	repo := initTestGitRepo(t)
	t.Setenv("APP_SECRET", "super-secret-value")

	wtDir, err := PrepareWorktree(repo, WorktreeOptions{
		Context:  context.Background(),
		TaskID:   "T-SETUP-ENV",
		SetupCmd: `printf '%s' "${APP_SECRET:-clean}" > setup-env.txt`,
	})
	if err != nil {
		t.Fatalf("PrepareWorktree: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(wtDir, "setup-env.txt"))
	if err != nil {
		t.Fatalf("read setup-env.txt: %v", err)
	}
	if string(got) != "clean" {
		t.Fatalf("expected APP_SECRET stripped from setup_cmd env, got %q", string(got))
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = PrepareWorktree(repo, WorktreeOptions{
		Context:  cancelCtx,
		TaskID:   "T-SETUP-CANCEL",
		SetupCmd: "sleep 10",
	})
	if err == nil {
		t.Fatal("expected canceled context to abort worktree_setup_cmd")
	}
}

func TestPrepareWorktreeSkipsSetupOnExistingAndCachesByLockfile(t *testing.T) {
	repo := initTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("add", "pnpm-lock.yaml")
	runGit("commit", "-m", "chore: add lockfile")

	counterFile := filepath.Join(t.TempDir(), "setup-count.txt")
	setupCmd := "mkdir -p node_modules && printf 'cached-dep\n' > node_modules/dep.txt && printf 'x' >> " + counterFile

	// Task 1: cache miss -> runs SetupCmd and populates .takt/cache/setup/<hash>.
	wt1, err := PrepareWorktree(repo, WorktreeOptions{
		TaskID:   "T-CACHE-1",
		SetupCmd: setupCmd,
	})
	if err != nil {
		t.Fatalf("PrepareWorktree T-CACHE-1: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(wt1, "node_modules", "dep.txt")); err != nil || string(data) != "cached-dep\n" {
		t.Fatalf("expected node_modules/dep.txt in wt1, got %q err=%v", string(data), err)
	}

	// Reusing existing worktree (resume/retry) must NOT re-run SetupCmd.
	if _, err := PrepareWorktree(repo, WorktreeOptions{
		TaskID:   "T-CACHE-1",
		SetupCmd: setupCmd,
	}); err != nil {
		t.Fatalf("PrepareWorktree T-CACHE-1 reuse: %v", err)
	}

	// Task 2 (fresh worktree, same lockfile): cache hit -> restores node_modules/dep.txt without running SetupCmd.
	wt2, err := PrepareWorktree(repo, WorktreeOptions{
		TaskID:   "T-CACHE-2",
		SetupCmd: setupCmd,
	})
	if err != nil {
		t.Fatalf("PrepareWorktree T-CACHE-2: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(wt2, "node_modules", "dep.txt")); err != nil || string(data) != "cached-dep\n" {
		t.Fatalf("expected cached node_modules/dep.txt in wt2, got %q err=%v", string(data), err)
	}

	counts, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counterFile: %v", err)
	}
	if len(counts) != 1 {
		t.Fatalf("expected SetupCmd to run exactly once across reuse and cache hit, ran %d times", len(counts))
	}
	if entries, err := os.ReadDir(filepath.Join(repo, ".takt", "cache", "setup")); err != nil || len(entries) == 0 {
		t.Fatalf("expected setup cache under .takt/cache/setup, entries=%v err=%v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".agents", "cache")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy .agents/cache not to be used, stat err=%v", err)
	}

	// Changing lockfile must invalidate cache and re-run SetupCmd.
	if err := os.WriteFile(filepath.Join(repo, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.1'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "pnpm-lock.yaml")
	runGit("commit", "-m", "chore: bump lockfile")

	if _, err := PrepareWorktree(repo, WorktreeOptions{
		TaskID:   "T-CACHE-3",
		SetupCmd: setupCmd,
	}); err != nil {
		t.Fatalf("PrepareWorktree T-CACHE-3: %v", err)
	}
	counts, err = os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counterFile after lockfile change: %v", err)
	}
	if len(counts) != 2 {
		t.Fatalf("expected SetupCmd to run again after lockfile change (2 total), ran %d times", len(counts))
	}
}

func TestAutoRebaseWorktreeIfStale_TableDriven(t *testing.T) {
	const longHead = "1234567890abcdef1234567890abcdef12345678"
	type testCase struct {
		name         string
		hasDirty     func(string) bool
		nilWriter    bool
		git          func(calls *[]string) gitCommandFunc
		wantWarn     []string
		forbidWarn   []string
		wantAbort    bool
		wantGitCalls int
	}
	cases := []testCase{
		{
			name:     "dirty worktree skips rebase",
			hasDirty: func(wt string) bool { return wt == "/wt" },
			git: func(calls *[]string) gitCommandFunc {
				return func(dir string, args ...string) (string, error) {
					*calls = append(*calls, dir+" "+strings.Join(args, " "))
					return "", errors.New("unexpected git call")
				}
			},
			wantGitCalls: 0,
		},
		{
			name: "repo rev-parse error returns silently",
			git: func(calls *[]string) gitCommandFunc {
				return func(dir string, args ...string) (string, error) {
					*calls = append(*calls, dir+" "+strings.Join(args, " "))
					if dir == "/repo" && strings.Join(args, " ") == "rev-parse HEAD" {
						return "", errors.New("no repo")
					}
					return "", errors.New("unexpected git call")
				}
			},
			wantGitCalls: 1,
		},
		{
			name: "worktree rev-parse error returns silently",
			git: func(calls *[]string) gitCommandFunc {
				return func(dir string, args ...string) (string, error) {
					*calls = append(*calls, dir+" "+strings.Join(args, " "))
					if dir == "/repo" {
						return longHead + "\n", nil
					}
					return "", errors.New("no worktree")
				}
			},
			wantGitCalls: 2,
		},
		{
			name: "empty repo head skips",
			git: func(calls *[]string) gitCommandFunc {
				return func(dir string, args ...string) (string, error) {
					*calls = append(*calls, dir+" "+strings.Join(args, " "))
					return "   \n", nil
				}
			},
			wantGitCalls: 2,
		},
		{
			name: "equal heads skip",
			git: func(calls *[]string) gitCommandFunc {
				return func(dir string, args ...string) (string, error) {
					*calls = append(*calls, dir+" "+strings.Join(args, " "))
					return longHead + "\n", nil
				}
			},
			wantGitCalls: 2,
		},
		{
			name: "not ancestor skips rebase",
			git: func(calls *[]string) gitCommandFunc {
				return func(dir string, args ...string) (string, error) {
					*calls = append(*calls, dir+" "+strings.Join(args, " "))
					switch strings.Join(args, " ") {
					case "rev-parse HEAD":
						if dir == "/repo" {
							return longHead, nil
						}
						return "bbbbbbbb", nil
					case "merge-base --is-ancestor bbbbbbbb " + longHead:
						return "", errors.New("not ancestor")
					default:
						return "", errors.New("unexpected git call")
					}
				}
			},
			wantGitCalls: 3,
		},
		{
			name: "rebase failure aborts and warns with short head",
			git: func(calls *[]string) gitCommandFunc {
				return func(dir string, args ...string) (string, error) {
					*calls = append(*calls, dir+" "+strings.Join(args, " "))
					switch strings.Join(args, " ") {
					case "rev-parse HEAD":
						if dir == "/repo" {
							return longHead, nil
						}
						return "bbbbbbbb", nil
					case "merge-base --is-ancestor bbbbbbbb " + longHead:
						return "", nil
					case "rebase " + longHead:
						return "", errors.New("conflict")
					case "rebase --abort":
						return "", nil
					default:
						return "", errors.New("unexpected git call")
					}
				}
			},
			wantWarn:     []string{"[WARN]", "12345678", "(aborted)"},
			wantAbort:    true,
			wantGitCalls: 5,
		},
		{
			name:      "rebase failure tolerates nil writer and short head",
			nilWriter: true,
			git: func(calls *[]string) gitCommandFunc {
				return func(dir string, args ...string) (string, error) {
					*calls = append(*calls, dir+" "+strings.Join(args, " "))
					switch strings.Join(args, " ") {
					case "rev-parse HEAD":
						if dir == "/repo" {
							return "abc", nil
						}
						return "bbbbbbbb", nil
					case "merge-base --is-ancestor bbbbbbbb abc":
						return "", nil
					case "rebase abc":
						return "", errors.New("conflict")
					case "rebase --abort":
						return "", nil
					default:
						return "", errors.New("unexpected git call")
					}
				}
			},
			wantAbort:    true,
			wantGitCalls: 5,
		},
		{
			name: "rebase success emits no warning",
			git: func(calls *[]string) gitCommandFunc {
				return func(dir string, args ...string) (string, error) {
					*calls = append(*calls, dir+" "+strings.Join(args, " "))
					switch strings.Join(args, " ") {
					case "rev-parse HEAD":
						if dir == "/repo" {
							return longHead, nil
						}
						return "bbbbbbbb", nil
					case "merge-base --is-ancestor bbbbbbbb " + longHead:
						return "", nil
					case "rebase " + longHead:
						return "", nil
					default:
						return "", errors.New("unexpected git call")
					}
				}
			},
			forbidWarn:   []string{"[WARN]"},
			wantGitCalls: 4,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			git := tc.git(&calls)
			var buf bytes.Buffer
			var writer io.Writer = &buf
			if tc.nilWriter {
				writer = nil
			}
			autoRebaseWorktreeIfStaleWithCheck("/repo", "/wt", writer, git, tc.hasDirty)
			if len(calls) != tc.wantGitCalls {
				t.Fatalf("git calls = %d (%v), want %d", len(calls), calls, tc.wantGitCalls)
			}
			aborted := false
			for _, call := range calls {
				if strings.Contains(call, "rebase --abort") {
					aborted = true
				}
			}
			if aborted != tc.wantAbort {
				t.Fatalf("aborted = %v, want %v (calls=%v)", aborted, tc.wantAbort, calls)
			}
			out := buf.String()
			for _, want := range tc.wantWarn {
				if !strings.Contains(out, want) {
					t.Fatalf("warning %q missing from %q", want, out)
				}
			}
			for _, forbid := range tc.forbidWarn {
				if strings.Contains(out, forbid) {
					t.Fatalf("warning should not contain %q, got %q", forbid, out)
				}
			}
		})
	}
}

func TestPrepareWorktree_TableDriven(t *testing.T) {
	type testCase struct {
		name    string
		prepare func(t *testing.T, repo string) (string, error)
		wantErr string
		verify  func(t *testing.T, repo, wtDir string)
	}
	cases := []testCase{
		{
			name: "skip worker requires existing worktree",
			prepare: func(t *testing.T, repo string) (string, error) {
				return PrepareWorktree(repo, WorktreeOptions{TaskID: "T-SKIP-MISSING", SkipWorker: true})
			},
			wantErr: "not found for -skip-worker",
		},
		{
			name: "worktree copies error propagates",
			prepare: func(t *testing.T, repo string) (string, error) {
				return PrepareWorktree(repo, WorktreeOptions{TaskID: "T-COPY-ERR", WorktreeCopies: []string{"../escape"}})
			},
			wantErr: "escapes repository root",
		},
		{
			name: "setup command failure propagates",
			prepare: func(t *testing.T, repo string) (string, error) {
				return PrepareWorktree(repo, WorktreeOptions{TaskID: "T-SETUP-FAIL", SetupCmd: "exit 7"})
			},
			wantErr: "failed",
		},
		{
			name: "reuses existing branch for GATE_PASSED",
			prepare: func(t *testing.T, repo string) (string, error) {
				if err := GitRun(repo, "branch", "wt/T-GATE", "HEAD"); err != nil {
					t.Fatal(err)
				}
				return PrepareWorktree(repo, WorktreeOptions{TaskID: "T-GATE", TaskStatus: "GATE_PASSED"})
			},
			verify: func(t *testing.T, repo, wtDir string) {
				out, err := GitOutput(wtDir, "rev-parse", "--abbrev-ref", "HEAD")
				if err != nil || strings.TrimSpace(out) != "wt/T-GATE" {
					t.Fatalf("expected wt/T-GATE checked out, got %q err=%v", out, err)
				}
			},
		},
		{
			name: "reuses existing branch for INTEGRATE_FAILED",
			prepare: func(t *testing.T, repo string) (string, error) {
				if err := GitRun(repo, "branch", "wt/T-INTEGRATE", "HEAD"); err != nil {
					t.Fatal(err)
				}
				return PrepareWorktree(repo, WorktreeOptions{TaskID: "T-INTEGRATE", TaskStatus: "INTEGRATE_FAILED"})
			},
			verify: func(t *testing.T, repo, wtDir string) {
				out, err := GitOutput(wtDir, "rev-parse", "--abbrev-ref", "HEAD")
				if err != nil || strings.TrimSpace(out) != "wt/T-INTEGRATE" {
					t.Fatalf("expected wt/T-INTEGRATE checked out, got %q err=%v", out, err)
				}
			},
		},
		{
			name: "worktree add error propagates",
			prepare: func(t *testing.T, repo string) (string, error) {
				if err := GitRun(repo, "branch", "wt/T-ADD-FAIL", "HEAD"); err != nil {
					t.Fatal(err)
				}
				other := filepath.Join(t.TempDir(), "other-wt")
				if err := GitRun(repo, "worktree", "add", other, "wt/T-ADD-FAIL"); err != nil {
					t.Fatal(err)
				}
				return PrepareWorktree(repo, WorktreeOptions{TaskID: "T-ADD-FAIL", TaskStatus: "GATE_PASSED"})
			},
			wantErr: "git worktree add",
		},
		{
			name: "symlinks node_modules and skips existing link",
			prepare: func(t *testing.T, repo string) (string, error) {
				rootNM := filepath.Join(repo, "node_modules")
				if err := os.MkdirAll(rootNM, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(rootNM, "dep.js"), []byte("module.exports = {};\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-NM", NeedsNodeModules: true})
				if err != nil {
					return "", err
				}
				if _, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-NM", NeedsNodeModules: true, SkipWorker: true}); err != nil {
					return "", err
				}
				return wtDir, nil
			},
			verify: func(t *testing.T, repo, wtDir string) {
				link := filepath.Join(wtDir, "node_modules")
				info, err := os.Lstat(link)
				if err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("expected node_modules symlink, mode=%v err=%v", info.Mode(), err)
				}
				if data, err := os.ReadFile(filepath.Join(link, "dep.js")); err != nil || !strings.Contains(string(data), "module.exports") {
					t.Fatalf("unexpected node_modules content %q err=%v", string(data), err)
				}
			},
		},
		{
			name: "reusing existing worktree auto rebases onto upstream",
			prepare: func(t *testing.T, repo string) (string, error) {
				if _, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-REUSE"}); err != nil {
					return "", err
				}
				// Advance upstream after the worktree was created.
				if err := os.WriteFile(filepath.Join(repo, "upstream2.txt"), []byte("up\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := GitRun(repo, "add", "upstream2.txt"); err != nil {
					t.Fatal(err)
				}
				if err := GitRun(repo, "commit", "-m", "chore: upstream change"); err != nil {
					t.Fatal(err)
				}
				return PrepareWorktree(repo, WorktreeOptions{TaskID: "T-REUSE"})
			},
			verify: func(t *testing.T, repo, wtDir string) {
				repoHead, err := GitOutput(repo, "rev-parse", "HEAD")
				if err != nil {
					t.Fatal(err)
				}
				wtHead, err := GitOutput(wtDir, "rev-parse", "HEAD")
				if err != nil {
					t.Fatal(err)
				}
				if strings.TrimSpace(repoHead) != strings.TrimSpace(wtHead) {
					t.Fatalf("expected worktree at %s, got %s", strings.TrimSpace(repoHead), strings.TrimSpace(wtHead))
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := initTestGitRepo(t)
			wtDir, err := tc.prepare(t, repo)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("PrepareWorktree: %v", err)
			}
			if tc.verify != nil {
				tc.verify(t, repo, wtDir)
			}
		})
	}
}

func TestCommitWorktree_TableDriven(t *testing.T) {
	type testCase struct {
		name    string
		run     func(t *testing.T, repo string) (string, error)
		wantErr string
		verify  func(t *testing.T, repo, wtDir, hash string)
	}
	cases := []testCase{
		{
			name: "add failure propagates",
			run: func(t *testing.T, repo string) (string, error) {
				wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-C-ADD"})
				if err != nil {
					t.Fatal(err)
				}
				return CommitWorktree(repo, wtDir, "T-C-ADD", "feat: x", []string{"missing.txt"})
			},
			wantErr: "git add in worktree",
		},
		{
			name: "commit failure resets index",
			run: func(t *testing.T, repo string) (string, error) {
				wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-C-COMMIT"})
				if err != nil {
					t.Fatal(err)
				}
				return CommitWorktree(repo, wtDir, "T-C-COMMIT", "feat: noop", []string{"README.md"})
			},
			wantErr: "git commit in worktree",
		},
		{
			name: "no changed files and no unintegrated commit fails",
			run: func(t *testing.T, repo string) (string, error) {
				wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-C-EMPTY"})
				if err != nil {
					t.Fatal(err)
				}
				return CommitWorktree(repo, wtDir, "T-C-EMPTY", "feat: empty", nil)
			},
			wantErr: "no changed files or unintegrated commit",
		},
		{
			name: "changed files commit succeeds",
			run: func(t *testing.T, repo string) (string, error) {
				wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-C-OK"})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wtDir, "new.txt"), []byte("ok\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return CommitWorktree(repo, wtDir, "T-C-OK", "feat: new", []string{"new.txt"})
			},
			verify: func(t *testing.T, repo, wtDir, hash string) {
				if len(hash) < 7 {
					t.Fatalf("expected full hash, got %q", hash)
				}
			},
		},
		{
			name: "precommitted worktree succeeds without changed files",
			run: func(t *testing.T, repo string) (string, error) {
				wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-C-PRE"})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wtDir, "pre.txt"), []byte("pre\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := GitRun(wtDir, "add", "pre.txt"); err != nil {
					t.Fatal(err)
				}
				if err := GitRun(wtDir, "commit", "-m", "feat: pre"); err != nil {
					t.Fatal(err)
				}
				return CommitWorktree(repo, wtDir, "T-C-PRE", "ignored", nil)
			},
			verify: func(t *testing.T, repo, wtDir, hash string) {
				if len(hash) < 7 {
					t.Fatalf("expected full hash, got %q", hash)
				}
			},
		},
		{
			name: "rev-parse failure in non-git dir propagates",
			run: func(t *testing.T, repo string) (string, error) {
				wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-C-RP"})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wtDir, "rp.txt"), []byte("rp\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := GitRun(wtDir, "add", "rp.txt"); err != nil {
					t.Fatal(err)
				}
				if err := GitRun(wtDir, "commit", "-m", "feat: rp"); err != nil {
					t.Fatal(err)
				}
				return CommitWorktree(repo, t.TempDir(), "T-C-RP", "ignored", nil)
			},
			wantErr: "worktree rev-parse HEAD",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := initTestGitRepo(t)
			hash, err := tc.run(t, repo)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CommitWorktree: %v", err)
			}
			if tc.verify != nil {
				tc.verify(t, repo, "", hash)
			}
		})
	}
}

func TestIntegrateWorktree_TableDriven(t *testing.T) {
	type testCase struct {
		name    string
		run     func(t *testing.T, repo string, cleaned *[]string) (string, error)
		wantErr string
		verify  func(t *testing.T, repo string, cleaned []string)
	}
	cases := []testCase{
		{
			name: "commit failure propagates",
			run: func(t *testing.T, repo string, _ *[]string) (string, error) {
				wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-I-COMMIT"})
				if err != nil {
					t.Fatal(err)
				}
				return IntegrateWorktree(repo, wtDir, "T-I-COMMIT", "feat: missing", []string{"missing.txt"}, nil)
			},
			wantErr: "git add in worktree",
		},
		{
			name: "merge conflict propagates and leaves worktree",
			run: func(t *testing.T, repo string, _ *[]string) (string, error) {
				wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-I-CONF"})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("main\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := GitRun(repo, "add", "base.txt"); err != nil {
					t.Fatal(err)
				}
				if err := GitRun(repo, "commit", "-m", "chore: main change"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wtDir, "base.txt"), []byte("wt\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return IntegrateWorktree(repo, wtDir, "T-I-CONF", "feat: conflict", []string{"base.txt"}, nil)
			},
			wantErr: "merge --ff-only failed",
			verify: func(t *testing.T, repo string, cleaned []string) {
				if len(cleaned) != 0 {
					t.Fatalf("expected no cleanup callbacks on merge failure, got %v", cleaned)
				}
				if _, err := os.Stat(filepath.Join(repo, ".worktrees", "T-I-CONF")); err != nil {
					t.Fatalf("expected failed worktree to remain: %v", err)
				}
			},
		},
		{
			name: "success commits merges and cleans up",
			run: func(t *testing.T, repo string, cleaned *[]string) (string, error) {
				wtDir, err := PrepareWorktree(repo, WorktreeOptions{TaskID: "T-I-OK"})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wtDir, "feature2.txt"), []byte("feature\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return IntegrateWorktree(repo, wtDir, "T-I-OK", "feat: feature2", []string{"feature2.txt"}, func(id string) {
					*cleaned = append(*cleaned, id)
				})
			},
			verify: func(t *testing.T, repo string, cleaned []string) {
				if len(cleaned) != 1 || cleaned[0] != "T-I-OK" {
					t.Fatalf("expected T-I-OK cleanup callback, got %v", cleaned)
				}
				if data, err := os.ReadFile(filepath.Join(repo, "feature2.txt")); err != nil || string(data) != "feature\n" {
					t.Fatalf("expected feature2.txt merged, got %q err=%v", string(data), err)
				}
				if _, err := os.Stat(filepath.Join(repo, ".worktrees", "T-I-OK")); !os.IsNotExist(err) {
					t.Fatalf("expected worktree removed, stat err=%v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := initTestGitRepo(t)
			var cleaned []string
			hash, err := tc.run(t, repo, &cleaned)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
			} else {
				if err != nil {
					t.Fatalf("IntegrateWorktree: %v", err)
				}
				if hash == "" {
					t.Fatal("expected non-empty integrated hash")
				}
			}
			if tc.verify != nil {
				tc.verify(t, repo, cleaned)
			}
		})
	}
}

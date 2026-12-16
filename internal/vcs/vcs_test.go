package vcs

import (
	"context"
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

	// Task 1: cache miss -> runs SetupCmd and populates .agents/cache/<hash>.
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

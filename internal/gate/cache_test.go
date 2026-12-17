package gate

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
)

func initTempGitRepo(t testing.TB) string {
	t.Helper()
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-q")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".worktrees/\n.takt/\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write app.go: %v", err)
	}
	run("add", ".gitignore", "app.go")
	run("commit", "-q", "-m", "init")
	return repo
}

func TestCheckCacheHitAndInvalidation(t *testing.T) {
	repo := initTempGitRepo(t)
	counterFile := filepath.Join(t.TempDir(), "runs.log")
	checkCmd := fmt.Sprintf("echo run >> %q", counterFile)

	task := plan.Task{
		ID:             "T-CACHE",
		TargetedChecks: []string{checkCmd},
	}

	// 1. First run: executes command and stores cache under repo/.takt/cache.
	if err := RunTargetedChecks(context.Background(), repo, task); err != nil {
		t.Fatalf("first RunTargetedChecks failed: %v", err)
	}
	data, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counter: %v", err)
	}
	if got := len(strings.Split(strings.TrimSpace(string(data)), "\n")); got != 1 {
		t.Fatalf("expected 1 execution on cold cache, got %d", got)
	}
	matches, err := filepath.Glob(filepath.Join(repo, ".takt", "cache", "check_*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 check cache file, got %v (err=%v)", matches, err)
	}

	// 2. Second run with identical tree: hits cache and skips command.
	if err := RunTargetedChecks(context.Background(), repo, task); err != nil {
		t.Fatalf("second RunTargetedChecks failed: %v", err)
	}
	data, _ = os.ReadFile(counterFile)
	if got := len(strings.Split(strings.TrimSpace(string(data)), "\n")); got != 1 {
		t.Fatalf("expected cache hit (still 1 execution), got %d", got)
	}

	// 3. Modify tracked file: fingerprint changes -> command re-runs.
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(1) }\n"), 0o644); err != nil {
		t.Fatalf("modify app.go: %v", err)
	}
	if err := RunTargetedChecks(context.Background(), repo, task); err != nil {
		t.Fatalf("third RunTargetedChecks failed: %v", err)
	}
	data, _ = os.ReadFile(counterFile)
	if got := len(strings.Split(strings.TrimSpace(string(data)), "\n")); got != 2 {
		t.Fatalf("expected 2 executions after file change, got %d", got)
	}

	// 4. Opt-out via TAKT_NO_CHECK_CACHE=1: bypasses cache even when unchanged.
	t.Setenv("TAKT_NO_CHECK_CACHE", "1")
	if err := RunTargetedChecks(context.Background(), repo, task); err != nil {
		t.Fatalf("fourth RunTargetedChecks with cache disabled failed: %v", err)
	}
	data, _ = os.ReadFile(counterFile)
	if got := len(strings.Split(strings.TrimSpace(string(data)), "\n")); got != 3 {
		t.Fatalf("expected 3 executions with TAKT_NO_CHECK_CACHE=1, got %d", got)
	}
}

func TestCheckCacheNeverCachesFailures(t *testing.T) {
	repo := initTempGitRepo(t)
	counterFile := filepath.Join(t.TempDir(), "fail_runs.log")
	checkCmd := fmt.Sprintf("echo run >> %q && exit 1", counterFile)

	task := plan.Task{
		ID:             "T-FAIL",
		TargetedChecks: []string{checkCmd},
	}

	if err := RunTargetedChecks(context.Background(), repo, task); err == nil {
		t.Fatalf("expected first run to fail")
	}
	if err := RunTargetedChecks(context.Background(), repo, task); err == nil {
		t.Fatalf("expected second run to fail")
	}
	data, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counter: %v", err)
	}
	if got := len(strings.Split(strings.TrimSpace(string(data)), "\n")); got != 2 {
		t.Fatalf("expected failed check to run twice without caching, got %d", got)
	}
}

func TestCheckCacheResolvesWorktreeToMainRepoRoot(t *testing.T) {
	repo := initTempGitRepo(t)
	wtDir := filepath.Join(repo, ".worktrees", "T1")
	cmd := exec.Command("git", "-C", repo, "worktree", "add", "-q", "-B", "wt/T1", wtDir, "HEAD")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, string(out))
	}
	defer func() {
		_ = exec.Command("git", "-C", repo, "worktree", "remove", "--force", wtDir).Run()
	}()

	counterFile := filepath.Join(t.TempDir(), "wt_runs.log")
	task := plan.Task{
		ID:             "T1",
		TargetedChecks: []string{fmt.Sprintf("echo wt >> %q", counterFile)},
	}

	if err := RunTargetedChecks(context.Background(), wtDir, task); err != nil {
		t.Fatalf("worktree RunTargetedChecks failed: %v", err)
	}
	if err := RunTargetedChecks(context.Background(), wtDir, task); err != nil {
		t.Fatalf("worktree second RunTargetedChecks failed: %v", err)
	}

	data, _ := os.ReadFile(counterFile)
	if got := len(strings.Split(strings.TrimSpace(string(data)), "\n")); got != 1 {
		t.Fatalf("expected 1 execution in worktree with cache hit, got %d", got)
	}

	// Cache must live under main repoRoot/.takt/cache, never inside wtDir.
	if _, err := os.Stat(filepath.Join(wtDir, ".takt")); !os.IsNotExist(err) {
		t.Fatalf("expected no .takt dir inside worktree %s, got err=%v", wtDir, err)
	}
	matches, err := filepath.Glob(filepath.Join(repo, ".takt", "cache", "check_*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected cache file under main repo .takt/cache, got %v (err=%v)", matches, err)
	}
}

func TestResolveCacheRootCachesPerCleanedDir(t *testing.T) {
	repo := initTempGitRepo(t)
	absRepo, err := filepath.Abs(repo)
	if err != nil {
		t.Fatalf("abs repo: %v", err)
	}
	key := filepath.Clean(absRepo)
	cacheRootCache.Delete(key)
	t.Cleanup(func() { cacheRootCache.Delete(key) })

	first := ResolveCacheRoot(repo)
	cached, ok := cacheRootCache.Load(key)
	if !ok {
		t.Fatalf("expected ResolveCacheRoot to populate cache for %q", key)
	}
	if cached.(string) != first {
		t.Fatalf("cache entry %q != returned %q", cached.(string), first)
	}
	second := ResolveCacheRoot(filepath.Join(repo, "."))
	if second != first {
		t.Fatalf("expected cached root %q, got %q", first, second)
	}
}

func TestComputeCheckFingerprintForCommandScopedStability(t *testing.T) {
	repo := initTempGitRepo(t)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	mustWrite("go.mod", "module example.com/testrepo\n\ngo 1.22\n")
	mustWrite("internal/foo/foo.go", "package foo\n\nfunc Add(a, b int) int { return a + b }\n")
	mustWrite("internal/bar/bar.go", "package bar\n\nfunc Mul(a, b int) int { return a * b }\n")
	runGit("add", "go.mod", "internal/foo/foo.go", "internal/bar/bar.go")
	runGit("commit", "-q", "-m", "add packages")

	scopedCmd := "go test ./internal/foo/..."
	base := ComputeCheckFingerprintForCommand(repo, scopedCmd)
	if base == "" {
		t.Fatal("expected non-empty scoped fingerprint")
	}

	// Unrelated dirty change in internal/bar must not change the foo package fingerprint.
	mustWrite("internal/bar/bar.go", "package bar\n\nfunc Mul(a, b int) int { return a * b * 2 }\n")
	if got := ComputeCheckFingerprintForCommand(repo, scopedCmd); got != base {
		t.Fatalf("scoped fingerprint changed for unrelated dirty file: %q != %q", got, base)
	}

	// Committing unrelated package changes must also leave the scoped fingerprint stable.
	runGit("add", "internal/bar/bar.go")
	runGit("commit", "-q", "-m", "update bar")
	if got := ComputeCheckFingerprintForCommand(repo, scopedCmd); got != base {
		t.Fatalf("scoped fingerprint changed after unrelated commit: %q != %q", got, base)
	}

	// Changing a file inside the scoped package must invalidate the fingerprint.
	mustWrite("internal/foo/foo.go", "package foo\n\nfunc Add(a, b int) int { return a + b + 1 }\n")
	if got := ComputeCheckFingerprintForCommand(repo, scopedCmd); got == base {
		t.Fatalf("scoped fingerprint did not change after scoped file edit: %q", got)
	}

	// Unscoped commands fall back to the repo-wide fingerprint.
	unscoped := ComputeCheckFingerprintForCommand(repo, "go test ./...")
	if unscoped != ComputeCheckFingerprint(repo) {
		t.Fatalf("expected repo-wide fallback fingerprint")
	}
}

func BenchmarkComputeCheckFingerprint(b *testing.B) {
	repo := initTempGitRepo(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := ComputeCheckFingerprint(repo); got == "" {
			b.Fatal("empty fingerprint")
		}
	}
}

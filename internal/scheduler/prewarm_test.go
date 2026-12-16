package scheduler

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	cmds := [][]string{
		{"git", "-C", repo, "init"},
		{"git", "-C", repo, "config", "user.email", "test@example.com"},
		{"git", "-C", repo, "config", "user.name", "Test"},
	}
	for _, args := range cmds {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v\n%s", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", "README.md").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("git", "-C", repo, "commit", "-m", "chore: init").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, string(out))
	}
	return repo
}

func TestWorktreePrewarmerRebasesAndCleansUnused(t *testing.T) {
	repo := initTempGitRepo(t)
	tasks := []plan.Task{
		{ID: "T1", Wave: 1, Status: plan.StatusInProgress},
		{ID: "T2", Wave: 2, Status: plan.StatusTodo},
		{ID: "T3", Wave: 2, Status: plan.StatusTodo},
	}
	p := &plan.Plan{Tasks: tasks}
	var wtMu sync.Mutex
	pw := newWorktreePrewarmer(repo, p, RunConfig{Concurrency: 2}, &wtMu)

	running := map[int]bool{0: true}
	pw.PrewarmCandidates(tasks, running, 2)

	// Advance repo HEAD before claiming T2 so AutoRebaseWorktreeIfStale must rebase it.
	if err := os.WriteFile(filepath.Join(repo, "extra.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", "extra.txt").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("git", "-C", repo, "commit", "-m", "feat: advance head").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, string(out))
	}
	expectedHead := vcs.CurrentHead(repo)

	dir2, err := pw.TakeOrPrepare(tasks[1])
	if err != nil {
		t.Fatalf("TakeOrPrepare T2 failed: %v", err)
	}
	wtHeadOut, err := vcs.GitOutput(dir2, "rev-parse", "--short", "HEAD")
	if err != nil {
		t.Fatalf("rev-parse wt T2: %v", err)
	}
	if !strings.HasPrefix(expectedHead, strings.TrimSpace(wtHeadOut)) && !strings.HasPrefix(strings.TrimSpace(wtHeadOut), expectedHead) {
		// Compare full rev-parse HEAD
		fullRepoHead, _ := vcs.GitOutput(repo, "rev-parse", "HEAD")
		fullWtHead, _ := vcs.GitOutput(dir2, "rev-parse", "HEAD")
		if strings.TrimSpace(fullRepoHead) != strings.TrimSpace(fullWtHead) {
			t.Fatalf("expected prewarmed T2 worktree rebased onto %s, got %s", strings.TrimSpace(fullRepoHead), strings.TrimSpace(fullWtHead))
		}
	}

	// Clean T2 and let CleanupUnused clean unclaimed T3
	if err := vcs.CleanWorktree(repo, "T2", nil); err != nil {
		t.Fatalf("CleanWorktree T2: %v", err)
	}
	var cleanWg sync.WaitGroup
	pw.CleanupUnused(&cleanWg)
	cleanWg.Wait()

	if _, err := os.Stat(filepath.Join(repo, ".worktrees", "T3")); !os.IsNotExist(err) {
		t.Fatalf("expected unclaimed prewarmed T3 worktree to be cleaned up, stat err=%v", err)
	}
}

func TestPrewarmAndPrepareDecoupledFromRateLimitCooldown(t *testing.T) {
	repo := initTempGitRepo(t)
	tasks := []plan.Task{
		{ID: "T1", Wave: 1, Status: plan.StatusInProgress},
		{ID: "T2", Wave: 1, Status: plan.StatusTodo},
	}
	p := &plan.Plan{Tasks: tasks}
	var wtMu sync.Mutex
	pw := newWorktreePrewarmer(repo, p, RunConfig{Concurrency: 2}, &wtMu)

	rl := worker.NewRateLimiter(2)
	backoff, _ := rl.RecordRunnerRateLimit("pi")
	if backoff < 2*time.Second {
		t.Fatalf("expected cooldown backoff >= 2s, got %v", backoff)
	}

	done := make(chan error, 1)
	go func() {
		pw.PrewarmCandidates(tasks, map[int]bool{0: true}, 2)
		dir, _, err := prepareTaskWorktree(pw, tasks[1], nil)
		if err != nil {
			done <- err
			return
		}
		if _, statErr := os.Stat(dir); statErr != nil {
			done <- statErr
			return
		}
		done <- vcs.CleanWorktree(repo, "T2", nil)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("prewarm/prepare failed during active cooldown: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("prewarm/prepare blocked on active API rate-limit cooldown")
	}
}

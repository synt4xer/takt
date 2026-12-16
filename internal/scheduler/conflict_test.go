package scheduler

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

func TestMergeWorktreeWithSemanticConflictResolver(t *testing.T) {
	repo := initTempGitRepo(t)
	sharedPath := filepath.Join(repo, "shared.txt")
	if err := os.WriteFile(sharedPath, []byte("line1\nline2\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", "shared.txt").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("git", "-C", repo, "commit", "-m", "feat: base shared").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, string(out))
	}

	// Prepare worktree T1 at base commit before advancing main
	wtDir, err := vcs.PrepareWorktree(repo, vcs.WorktreeOptions{TaskID: "T-CONFLICT"})
	if err != nil {
		t.Fatalf("PrepareWorktree: %v", err)
	}

	// Advance main on the same lines to force a real 3-way conflict
	if err := os.WriteFile(sharedPath, []byte("line1\nfrom-main\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", "shared.txt").CombinedOutput(); err != nil {
		t.Fatalf("git add main: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("git", "-C", repo, "commit", "-m", "feat: main change").CombinedOutput(); err != nil {
		t.Fatalf("git commit main: %v\n%s", err, string(out))
	}

	// Modify same line in worktree and commit
	if err := os.WriteFile(filepath.Join(wtDir, "shared.txt"), []byte("line1\nfrom-worker\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtHead, err := vcs.CommitWorktree(repo, wtDir, "T-CONFLICT", "feat: worker change", []string{"shared.txt"})
	if err != nil {
		t.Fatalf("CommitWorktree: %v", err)
	}

	reg := worker.NewRegistry()
	resolverCalled := false
	reg.Register(&stubWorkerAdapter{
		name: "stub-resolver",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			resolverCalled = true
			if !strings.Contains(req.Prompt, "<<<<<<<") || !strings.Contains(req.Prompt, "shared.txt") {
				t.Fatalf("expected conflict markers and filename in resolver prompt")
			}
			// Semantically combine both edits
			if err := os.WriteFile(filepath.Join(req.WorkDir, "shared.txt"), []byte("line1\nfrom-main\nfrom-worker\nline3\n"), 0o644); err != nil {
				return worker.RunResult{}, err
			}
			return worker.RunResult{RawOutput: "resolved"}, nil
		},
	})

	p := &plan.Plan{Model: "m1", Runner: "stub-resolver"}
	task := plan.Task{
		ID:             "T-CONFLICT",
		Title:          "Merge conflict test",
		Requirements:   []string{"Keep both changes"},
		TargetedChecks: []string{"grep -q 'from-main' shared.txt && grep -q 'from-worker' shared.txt"},
	}

	hash, err := vcs.MergeWorktreeWithResolver(repo, task.ID, wtHead, func(conflictFiles []string) error {
		return ResolveMergeConflicts(context.Background(), repo, p, task, RunConfig{Runner: "stub-resolver"}, reg, conflictFiles)
	})
	if err != nil {
		t.Fatalf("MergeWorktreeWithResolver failed: %v", err)
	}
	if !resolverCalled || hash == "" {
		t.Fatalf("expected resolverCalled=true and non-empty hash, got called=%v hash=%q", resolverCalled, hash)
	}
	merged, err := os.ReadFile(sharedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(merged), "from-main") || !strings.Contains(string(merged), "from-worker") {
		t.Fatalf("expected combined resolution in shared.txt, got:\n%s", string(merged))
	}
}

func TestResolveMergeConflictsRoutesPiOverrideThroughRegistry(t *testing.T) {
	repo := t.TempDir()
	conflictPath := filepath.Join(repo, "conflict.txt")
	if err := os.WriteFile(conflictPath, []byte("<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> feat\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := worker.NewRegistry()
	resolverCalled := false
	reg.Register(&stubWorkerAdapter{
		name: "pi",
		fn: func(ctx context.Context, req worker.RunRequest) (worker.RunResult, error) {
			resolverCalled = true
			if req.TaskID != "T-PI-merge" {
				t.Errorf("expected merge micro-task ID T-PI-merge, got %q", req.TaskID)
			}
			if err := os.WriteFile(filepath.Join(req.WorkDir, "conflict.txt"), []byte("resolved\n"), 0o644); err != nil {
				return worker.RunResult{}, err
			}
			return worker.RunResult{RawOutput: "resolved"}, nil
		},
	})

	p := &plan.Plan{Model: "m1", Runner: "pi"}
	task := plan.Task{
		ID:             "T-PI",
		Title:          "Pi conflict resolver routing",
		TargetedChecks: []string{"test -f conflict.txt"},
	}
	if err := ResolveMergeConflicts(context.Background(), repo, p, task, RunConfig{Runner: "pi"}, reg, []string{"conflict.txt"}); err != nil {
		t.Fatalf("ResolveMergeConflicts failed: %v", err)
	}
	if !resolverCalled {
		t.Fatal("expected registry pi override to handle conflict resolution")
	}
}

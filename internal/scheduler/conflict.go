package scheduler

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/synt4xer/takt/internal/gate"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/worker"
)

const maxConflictPromptBytes = 24 * 1024

// ResolveMergeConflicts invokes a bounded micro-task worker to resolve git conflict markers
// in conflictFiles inside repoRoot, then re-verifies with the task's deterministic targeted checks.
func ResolveMergeConflicts(
	ctx context.Context,
	repoRoot string,
	p *plan.Plan,
	t plan.Task,
	cfg RunConfig,
	registry *worker.Registry,
	conflictFiles []string,
) error {
	if len(conflictFiles) == 0 {
		return nil
	}
	prompt := buildConflictResolutionPrompt(repoRoot, t, conflictFiles)
	runnerName := plan.ResolveTaskRunner(t, p, cfg.Runner)
	model := ""
	if p != nil {
		model = strings.TrimSpace(p.Model)
	}
	if strings.TrimSpace(t.Model) != "" {
		model = strings.TrimSpace(t.Model)
	}
	timeout := 2 * time.Minute
	if cfg.Timeout > 0 && cfg.Timeout < timeout {
		timeout = cfg.Timeout
	}
	resCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	env := worker.SanitizeWorkerEnv(os.Environ(), p.ExcludeRules, p.ForceInlineRules)
	var runErr error
	if strings.EqualFold(runnerName, "pi") {
		_, _, runErr = worker.RunPiWorkerWithProgressSandbox(resCtx, repoRoot, repoRoot, model, "medium", prompt, env, t.ID+"-merge", 1, 1, cfg.IdleTimeout, cfg.Sandbox, nil)
	} else {
		_, _, runErr = runTaskWithAdapter(resCtx, registry, runnerName, worker.RunRequest{
			TaskID:      t.ID + "-merge",
			WorkDir:     repoRoot,
			Model:       model,
			Thinking:    "medium",
			Prompt:      prompt,
			LogPath:     filepath.Join(repoRoot, ".agents", "logs", fmt.Sprintf("%s-merge.log", t.ID)),
			Timeout:     timeout,
			IdleTimeout: cfg.IdleTimeout,
			Sandbox:     cfg.Sandbox,
			Env:         env,
			Attempt:     1,
			MaxAttempts: 1,
		})
	}
	if runErr != nil {
		return fmt.Errorf("conflict resolver worker (%s): %w", runnerName, runErr)
	}

	if err := gate.RunTargetedChecks(ctx, repoRoot, t); err != nil {
		return fmt.Errorf("post-conflict targeted check failed: %w", err)
	}
	return nil
}

func buildConflictResolutionPrompt(repoRoot string, t plan.Task, conflictFiles []string) string {
	var b strings.Builder
	b.WriteString("You are resolving a git cherry-pick merge conflict in the integration repository.\n")
	b.WriteString("Rules:\n")
	b.WriteString("1. Edit ONLY the conflicted files listed below to remove all <<<<<<<, =======, >>>>>>> markers.\n")
	b.WriteString("2. Preserve both sides' intended functionality cleanly.\n")
	b.WriteString("3. Do NOT run git add, git commit, git cherry-pick, or git reset.\n\n")
	b.WriteString(fmt.Sprintf("## Task Context\n- ID: %s\n- Title: %s\n", t.ID, t.Title))
	if len(t.Requirements) > 0 {
		b.WriteString("- Requirements:\n")
		for _, r := range t.Requirements {
			b.WriteString("  - " + r + "\n")
		}
	}
	b.WriteString("\n## Conflicted Files\n")
	budget := maxConflictPromptBytes
	for _, rel := range conflictFiles {
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			b.WriteString(fmt.Sprintf("### %s\n(unreadable: %v)\n\n", rel, err))
			continue
		}
		snippet, truncated := plan.TruncateUTF8Safe(string(data), budget)
		budget -= len(snippet)
		b.WriteString(fmt.Sprintf("### %s\n```\n%s\n```\n", rel, snippet))
		if truncated {
			b.WriteString("<!-- truncated -->\n")
		}
		b.WriteString("\n")
		if budget <= 0 {
			break
		}
	}
	return b.String()
}

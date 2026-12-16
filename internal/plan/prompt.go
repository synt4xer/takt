package plan

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/synt4xer/takt/internal/vcs"
)

const staticPromptPrefix = `You are an isolated implementation worker executing a single scoped task inside a git worktree.

## Mandatory Execution Rules
1. Operate strictly inside the assigned git worktree using relative paths from . (avoid cd <worktree> && ... and avoid host-root paths outside the worktree).
2. Do NOT perform web searches or web fetches during scoped code implementation unless explicitly requested in Requirements. Do NOT re-read AGENTS.md, shared rule files, or any file already provided in the Preloaded Context Files section below.
3. Strictly modify ONLY files matching the Writable Files allowlist. Never create, edit, or delete files outside that allowlist, and never touch anything under .agents/. If a required file is missing from Writable Files, stop immediately and output one exact line: NEED_FILE: <relative/path> — <concise reason> (recognized in plain text or JSON output).
4. Do NOT run git state-changing commands (git add, git commit, git checkout, git merge, git push, git reset, git worktree).
5. Do NOT run full test suites; the orchestrator runs TargetedChecks deterministically after you finish. You may run a quick syntax/compile check if helpful.
6. End your response with this exact compact structure:
STATUS: PASS | FAIL
FILES_MODIFIED: <comma-separated paths>
CHECKS: <short pass/fail summary>
BLOCKER: <none or concise reason>
`

// AppendContextFiles renders preloaded context files into b with line numbers and 24KB UTF-8 safe truncation.
func AppendContextFiles(b *strings.Builder, worktreeDir, heading string, files []string) {
	if len(files) == 0 {
		return
	}
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)
	b.WriteString("\n## " + heading + "\n")
	for _, cf := range sorted {
		relPath, startLine, endLine, symbol, hasRange, specErr := ParseContextSpec(cf)
		if specErr != nil {
			b.WriteString(fmt.Sprintf("### Context File: %s\n(invalid range: %v)\n\n", cf, specErr))
			continue
		}
		norm := vcs.NormalizeRelPath(relPath)
		fullPath := filepath.Join(worktreeDir, filepath.FromSlash(norm))
		data, err := os.ReadFile(fullPath)
		if err != nil {
			b.WriteString(fmt.Sprintf("### Context File: %s\n(unreadable: %v)\n\n", norm, err))
			continue
		}

		header := fmt.Sprintf("### Context File: %s", norm)
		var content string
		if symbol != "" {
			sStart, sEnd, symErr := ResolveSymbolLineRange(norm, data, symbol)
			if symErr != nil {
				b.WriteString(fmt.Sprintf("### Context File: %s#%s\n(%v)\n\n", norm, symbol, symErr))
				continue
			}
			header = fmt.Sprintf("### Context File: %s#%s (lines %d-%d)", norm, symbol, sStart, sEnd)
			sliced, sliceErr := SliceContextLines(data, sStart, sEnd)
			if sliceErr != nil {
				b.WriteString(fmt.Sprintf("%s\n(%v)\n\n", header, sliceErr))
				continue
			}
			content = sliced
		} else if hasRange {
			header = fmt.Sprintf("### Context File: %s (lines %d-%d)", norm, startLine, endLine)
			sliced, sliceErr := SliceContextLines(data, startLine, endLine)
			if sliceErr != nil {
				b.WriteString(fmt.Sprintf("%s\n(%v)\n\n", header, sliceErr))
				continue
			}
			content = sliced
		} else {
			content = NumberContextLines(data)
		}

		content, truncated := TruncateUTF8Safe(content, MaxContextFileBytes)
		b.WriteString(fmt.Sprintf("%s\n```\n%s\n```\n", header, content))
		if truncated {
			b.WriteString("<!-- truncated at 24KB -->\n")
		}
		b.WriteString("\n")
	}
}

// BuildWorkerPrompt builds the worker prompt using worktreeDir for context files.
func BuildWorkerPrompt(t Task, sharedContext []string, worktreeDir, feedback string) (string, error) {
	return BuildWorkerPromptWithBaseline(t, sharedContext, worktreeDir, worktreeDir, feedback, "")
}

// BuildWorkerPromptWithBaseline builds a KV-cache-stable worker prompt separating baselineDir context from retryContext.
func BuildWorkerPromptWithBaseline(t Task, sharedContext []string, baselineDir, worktreeDir, feedback, retryContext string) (string, error) {
	return BuildWorkerPromptPacked(t, sharedContext, baselineDir, worktreeDir, "", "", feedback, retryContext)
}

// BuildWorkerPromptPacked builds a KV-cache-stable worker prompt and appends bounded
// neighborhood context prefetched from cacheRoot/baselineDir for commitSHA.
func BuildWorkerPromptPacked(t Task, sharedContext []string, baselineDir, worktreeDir, cacheRoot, commitSHA, feedback, retryContext string) (string, error) {
	return BuildWorkerPromptPackedWithGuidance(t, sharedContext, baselineDir, worktreeDir, cacheRoot, commitSHA, feedback, retryContext, "")
}

// BuildWorkerPromptPackedWithGuidance builds a KV-cache-stable worker prompt with optional
// invariant runner-specific toolGuidance placed in the static prefix before Task Identity.
func BuildWorkerPromptPackedWithGuidance(t Task, sharedContext []string, baselineDir, worktreeDir, cacheRoot, commitSHA, feedback, retryContext, toolGuidance string) (string, error) {
	if strings.TrimSpace(baselineDir) == "" {
		baselineDir = worktreeDir
	}
	var b strings.Builder
	b.WriteString(staticPromptPrefix)
	if trimmed := strings.TrimSpace(toolGuidance); trimmed != "" {
		b.WriteString("\n## Runner Tool Guidance\n")
		b.WriteString(trimmed)
		b.WriteString("\n")
	}

	AppendContextFiles(&b, baselineDir, "Shared Context", sharedContext)

	b.WriteString("\n## Task Identity\n")
	b.WriteString(fmt.Sprintf("- ID: %s\n", t.ID))
	b.WriteString(fmt.Sprintf("- Title: %s\n", t.Title))
	b.WriteString(fmt.Sprintf("- Wave: %d\n", t.Wave))

	b.WriteString("\n## Writable Files\n")
	for _, f := range t.WritableFiles {
		b.WriteString(fmt.Sprintf("- %s\n", vcs.NormalizeAllowlistEntry(f)))
	}

	AppendContextFiles(&b, baselineDir, "Preloaded Context Files", t.ContextFiles)
	if packed := PackTaskContext(cacheRoot, baselineDir, commitSHA, t, sharedContext, DefaultNeighborhoodBudgetBytes); len(packed) > 0 {
		AppendContextFiles(&b, baselineDir, "Prefetched Neighborhood Context", packed)
	}

	if len(t.Requirements) > 0 {
		b.WriteString("\n## Requirements\n")
		for _, r := range t.Requirements {
			b.WriteString(fmt.Sprintf("- %s\n", r))
		}
	}

	if len(t.AcceptanceCriteria) > 0 {
		b.WriteString("\n## Acceptance Criteria\n")
		for _, ac := range t.AcceptanceCriteria {
			b.WriteString(fmt.Sprintf("- %s\n", ac))
		}
	}

	if strings.TrimSpace(feedback) != "" {
		b.WriteString("\n## Audit Feedback\n")
		b.WriteString(strings.TrimSpace(feedback))
		b.WriteString("\n")
	}

	if strings.TrimSpace(t.LastError) != "" {
		b.WriteString("\n## Previous Attempt Error\n```\n")
		b.WriteString(trimTailLines(t.LastError, 45))
		b.WriteString("\n```\n")
	}

	if strings.TrimSpace(retryContext) != "" {
		b.WriteString("\n" + strings.TrimSpace(retryContext) + "\n")
	}

	return b.String(), nil
}

func trimTailLines(s string, maxLines int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxLines <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n")
}

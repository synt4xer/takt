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

type contextSnapshotEntry struct {
	data []byte
	err  error
}

// ContextFileSnapshot holds the immutable baseline contents for shared and task context files.
type ContextFileSnapshot struct {
	baselineDir string
	files       map[string]contextSnapshotEntry
	packed      []string
	packedReady bool
	packMode    ContextPackMode
	writable    []string
}

// CaptureContextFileSnapshot freezes the baseline contents of shared and task context files.
func CaptureContextFileSnapshot(baselineDir string, sharedContext, contextFiles []string) *ContextFileSnapshot {
	s := &ContextFileSnapshot{
		baselineDir: baselineDir,
		files:       make(map[string]contextSnapshotEntry),
	}
	s.captureSpecs(sharedContext)
	s.captureSpecs(contextFiles)
	return s
}

func (s *ContextFileSnapshot) captureSpecs(files []string) {
	if s == nil {
		return
	}
	for _, cf := range files {
		relPath, _, _, _, _, err := ParseContextSpec(cf)
		if err != nil {
			continue
		}
		norm := vcs.NormalizeRelPath(relPath)
		if norm == "" {
			continue
		}
		if _, ok := s.files[norm]; ok {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(s.baselineDir, filepath.FromSlash(norm)))
		s.files[norm] = contextSnapshotEntry{data: data, err: readErr}
	}
}

// PrefetchNeighborhood freezes the prefetched neighborhood context list and contents once.
func (s *ContextFileSnapshot) PrefetchNeighborhood(cacheRoot, commitSHA string, t Task, sharedContext []string) {
	if s == nil || s.packedReady || strings.TrimSpace(s.baselineDir) == "" {
		return
	}
	s.packed = PackTaskContextWithMode(cacheRoot, s.baselineDir, commitSHA, t, sharedContext, DefaultNeighborhoodBudgetBytes, s.mode())
	s.writable = t.WritableFiles
	s.captureSpecs(s.writable)
	s.captureSpecs(s.packed)
	s.packedReady = true
}

func (s *ContextFileSnapshot) mode() ContextPackMode {
	if s == nil || s.packMode == "" {
		return ResolveContextPackModeFromEnv()
	}
	return NormalizeContextPackMode(string(s.packMode))
}

func (s *ContextFileSnapshot) appendContextFiles(b *strings.Builder, heading string, files []string) {
	if s == nil {
		AppendContextFiles(b, "", heading, files)
		return
	}
	renderContextFiles(b, heading, files, func(norm string) ([]byte, error) {
		if entry, ok := s.files[norm]; ok {
			return entry.data, entry.err
		}
		return nil, fmt.Errorf("context file %s not captured in baseline snapshot", norm)
	})
}

// AppendContextFiles renders preloaded context files into b with line numbers and 24KB UTF-8 safe truncation.
func AppendContextFiles(b *strings.Builder, worktreeDir, heading string, files []string) {
	if strings.TrimSpace(worktreeDir) == "" {
		worktreeDir = "."
	}
	renderContextFiles(b, heading, files, func(norm string) ([]byte, error) {
		return os.ReadFile(filepath.Join(worktreeDir, filepath.FromSlash(norm)))
	})
}

func renderContextFiles(b *strings.Builder, heading string, files []string, readFile func(norm string) ([]byte, error)) {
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
		data, err := readFile(norm)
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
	snapshot := CaptureContextFileSnapshot(baselineDir, sharedContext, t.ContextFiles)
	return BuildWorkerPromptPackedWithGuidanceSnapshot(t, sharedContext, snapshot, baselineDir, worktreeDir, cacheRoot, commitSHA, feedback, retryContext, toolGuidance)
}

// BuildWorkerPromptPackedWithGuidanceSnapshot builds a prompt from a frozen baseline snapshot
// so retries reuse byte-identical baseline context regardless of later filesystem changes.
func BuildWorkerPromptPackedWithGuidanceSnapshot(t Task, sharedContext []string, snapshot *ContextFileSnapshot, baselineDir, worktreeDir, cacheRoot, commitSHA, feedback, retryContext, toolGuidance string) (string, error) {
	if strings.TrimSpace(baselineDir) == "" {
		if snapshot != nil {
			baselineDir = snapshot.baselineDir
		}
		if strings.TrimSpace(baselineDir) == "" {
			baselineDir = worktreeDir
		}
	}
	if snapshot == nil {
		snapshot = CaptureContextFileSnapshot(baselineDir, sharedContext, t.ContextFiles)
	}

	var b strings.Builder
	b.WriteString(staticPromptPrefix)
	if trimmed := strings.TrimSpace(toolGuidance); trimmed != "" {
		b.WriteString("\n## Runner Tool Guidance\n")
		b.WriteString(trimmed)
		b.WriteString("\n")
	}

	snapshot.appendContextFiles(&b, "Shared Context", sharedContext)

	b.WriteString("\n## Task Identity\n")
	b.WriteString(fmt.Sprintf("- ID: %s\n", t.ID))
	b.WriteString(fmt.Sprintf("- Title: %s\n", t.Title))
	b.WriteString(fmt.Sprintf("- Wave: %d\n", t.Wave))

	b.WriteString("\n## Writable Files\n")
	for _, f := range t.WritableFiles {
		b.WriteString(fmt.Sprintf("- %s\n", vcs.NormalizeAllowlistEntry(f)))
	}

	snapshot.appendContextFiles(&b, "Preloaded Context Files", t.ContextFiles)
	snapshot.mode()
	if !snapshot.packedReady {
		snapshot.writable = t.WritableFiles
		snapshot.captureSpecs(snapshot.writable)
		snapshot.packed = PackTaskContextWithMode(cacheRoot, baselineDir, commitSHA, t, sharedContext, DefaultNeighborhoodBudgetBytes, snapshot.mode())
		snapshot.captureSpecs(snapshot.packed)
		snapshot.packedReady = true
	}
	if snapshot.mode() != ContextPackOff {
		snapshot.appendWritablePreload(&b)
	}
	if snapshot.mode() != ContextPackOff && len(snapshot.packed) > 0 {
		snapshot.appendPackedContextFiles(&b)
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

	retryTrimmed := strings.TrimSpace(retryContext)
	retryIncludesError := strings.Contains(retryTrimmed, "Previous Failure Summary:")
	if !retryIncludesError && strings.TrimSpace(t.LastError) != "" {
		b.WriteString("\n## Previous Attempt Error\n```\n")
		b.WriteString(trimTailLines(t.LastError, 45))
		b.WriteString("\n```\n")
	}

	if retryTrimmed != "" {
		b.WriteString("\n" + retryTrimmed + "\n")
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

func (s *ContextFileSnapshot) appendWritablePreload(b *strings.Builder) {
	entries := PreloadExistingWritableFiles(s.baselineDir, s.writable, s.mode())
	if len(entries) == 0 {
		return
	}
	b.WriteString("\n## Writable Files (Existing)\n")
	for _, e := range entries {
		fmt.Fprintf(b, "\n### %s", e.Path)
		if e.IsSkeleton {
			b.WriteString(" (skeleton — body omitted)")
		}
		b.WriteString("\n```\n")
		b.WriteString(e.Content)
		if !strings.HasSuffix(e.Content, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("```\n")
	}
}

func (s *ContextFileSnapshot) appendPackedContextFiles(b *strings.Builder) {
	b.WriteString("\n## Prefetched Neighborhood Context\n")
	mode := s.mode()
	for _, relPath := range s.packed {
		norm := vcs.NormalizeRelPath(relPath)
		entry, ok := s.files[norm]
		if !ok || entry.err != nil {
			continue
		}
		fmt.Fprintf(b, "\n### %s", relPath)
		if mode == ContextPackSkeleton {
			b.WriteString(" (skeleton)")
		}
		b.WriteString("\n```\n")
		content := PackedContentForFile(relPath, entry.data, mode)
		b.WriteString(content)
		if !strings.HasSuffix(content, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("```\n")
	}
}

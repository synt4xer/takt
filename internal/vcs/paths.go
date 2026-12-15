package vcs

import (
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var contextRangeRegex = regexp.MustCompile(`^(.+):(\d+)-(\d+)$`)

// NormalizeRelPath normalizes a repository-relative path using forward slashes.
func NormalizeRelPath(p string) string {
	s := strings.TrimSpace(p)
	s = strings.TrimPrefix(s, "./")
	cleaned := path.Clean(filepath.ToSlash(s))
	if cleaned == "." {
		return ""
	}
	return cleaned
}

// NormalizeAllowlistEntry normalizes a writable_files allowlist entry, preserving trailing slashes.
func NormalizeAllowlistEntry(p string) string {
	trimmed := strings.TrimSpace(p)
	if m := contextRangeRegex.FindStringSubmatch(trimmed); len(m) == 4 {
		trimmed = m[1]
	}
	hasTrailing := strings.HasSuffix(trimmed, "/")
	norm := NormalizeRelPath(trimmed)
	if norm == "" {
		return ""
	}
	if hasTrailing && !strings.HasSuffix(norm, "/") {
		return norm + "/"
	}
	return norm
}

// MatchesAllowlist reports whether p matches any entry in allowlist.
func MatchesAllowlist(p string, allowlist []string) bool {
	norm := NormalizeRelPath(p)
	for _, raw := range allowlist {
		entry := NormalizeAllowlistEntry(raw)
		if entry == "" {
			continue
		}
		if strings.HasSuffix(entry, "/") {
			if strings.HasPrefix(norm, entry) {
				return true
			}
		} else if norm == entry {
			return true
		}
	}
	return false
}

// ParsePorcelainPath extracts the path from a `git status --porcelain` line.
func ParsePorcelainPath(line string) string {
	if len(line) < 4 {
		return ""
	}
	raw := strings.TrimSpace(line[3:])
	if idx := strings.Index(raw, " -> "); idx >= 0 {
		raw = raw[idx+4:]
	}
	if strings.HasPrefix(raw, `"`) && strings.HasSuffix(raw, `"`) {
		if unq, err := strconv.Unquote(raw); err == nil {
			return unq
		}
	}
	return raw
}

// IsNonCodeFile reports whether path has a documentation or config data extension.
func IsNonCodeFile(p string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(p)))
	switch ext {
	case ".md", ".markdown", ".txt", ".json", ".yaml", ".yml", ".toml", ".csv":
		return true
	default:
		return false
	}
}

// IsCoveredByWorktreeCopies reports whether relPath is covered by any worktree_copies entry.
func IsCoveredByWorktreeCopies(relPath string, copies []string) bool {
	norm := NormalizeRelPath(relPath)
	for _, c := range copies {
		if norm == c || strings.HasPrefix(norm, c+"/") {
			return true
		}
	}
	return false
}

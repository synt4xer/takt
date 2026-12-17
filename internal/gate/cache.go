package gate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const checkCacheVersion = 1

var (
	cacheRootCache           = sync.Map{}
	manifestFingerprintFiles = []string{
		"go.mod",
		"go.sum",
		"package.json",
		"package-lock.json",
		"pnpm-lock.yaml",
		"yarn.lock",
	}
)

type cachedCheckResult struct {
	Version     int    `json:"version"`
	Kind        string `json:"kind"`
	Fingerprint string `json:"fingerprint"`
	Command     string `json:"command"`
	NonTestable bool   `json:"non_testable,omitempty"`
	CachedAt    string `json:"cached_at"`
}

func isCheckCacheDisabled() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("TAKT_NO_CHECK_CACHE")))
	return v == "1" || v == "true" || v == "yes"
}

func runBoundedGit(dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultHelperCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	return cmd.Output()
}

// ResolveCacheRoot returns the cache directory root for dir so check caches
// live under <repoRoot>/.takt/cache when dir is a worktree or .takt is
// gitignored, and fall back to os.TempDir()/takt-cache/<hash> otherwise so
// untracked .takt/ files never fail out-of-scope git status gates.
func ResolveCacheRoot(dir string) string {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		absDir = dir
	}
	absDir = filepath.Clean(absDir)
	if cached, ok := cacheRootCache.Load(absDir); ok {
		return cached.(string)
	}
	root := resolveCacheRootUncached(absDir)
	cacheRootCache.Store(absDir, root)
	return root
}

func resolveCacheRootUncached(absDir string) string {
	out, err := runBoundedGit(absDir, "rev-parse", "--git-common-dir")
	if err == nil {
		commonDir := strings.TrimSpace(string(out))
		if commonDir != "" {
			if !filepath.IsAbs(commonDir) {
				commonDir = filepath.Join(absDir, commonDir)
			}
			commonDir = filepath.Clean(commonDir)
			if filepath.Base(commonDir) == ".git" {
				mainRoot := filepath.Dir(commonDir)
				// Separate worktree: writing to mainRoot/.takt/cache never dirties wtDir.
				if filepath.Clean(mainRoot) != filepath.Clean(absDir) {
					return mainRoot
				}
				// Main repo: only write .takt/cache inside repo if .takt/ is gitignored.
				if _, ignoreErr := runBoundedGit(mainRoot, "check-ignore", "-q", ".takt/"); ignoreErr == nil {
					return mainRoot
				}
			}
		}
	}
	sum := sha256.Sum256([]byte(absDir))
	return filepath.Join(os.TempDir(), "takt-cache-"+hex.EncodeToString(sum[:8]))
}

// ComputeCheckFingerprint returns a deterministic SHA-256 fingerprint of
// dir's git HEAD and all modified/staged/untracked file contents (excluding .takt/).
// Returns "" if dir is not a git repository with a valid HEAD.
func ComputeCheckFingerprint(dir string) string {
	headOut, err := runBoundedGit(dir, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	headSHA := strings.TrimSpace(string(headOut))
	if headSHA == "" {
		return ""
	}

	statusOut, err := runBoundedGit(dir, "status", "--porcelain", "-z", "--untracked-files=all", "--", ".", ":!.takt")
	if err != nil {
		return ""
	}

	entries := parsePorcelainZEntries(statusOut)
	sort.Strings(entries)

	h := sha256.New()
	_, _ = fmt.Fprintf(h, "HEAD:%s\n", headSHA)
	writePorcelainFingerprint(h, dir, entries)
	return hex.EncodeToString(h.Sum(nil))
}

func writePorcelainFingerprint(h hash.Hash, dir string, entries []string) {
	for _, entry := range entries {
		if len(entry) < 4 {
			continue
		}
		statusCode := entry[:2]
		relPath := entry[3:]
		_, _ = fmt.Fprintf(h, "%s:%s:", statusCode, relPath)
		absPath := filepath.Join(dir, filepath.FromSlash(relPath))
		info, statErr := os.Lstat(absPath)
		if statErr != nil {
			_, _ = io.WriteString(h, "<missing>\n")
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(absPath)
			_, _ = fmt.Fprintf(h, "<symlink:%s>\n", target)
			continue
		}
		if info.IsDir() {
			_, _ = io.WriteString(h, "<dir>\n")
			continue
		}
		f, openErr := os.Open(absPath)
		if openErr != nil {
			_, _ = io.WriteString(h, "<unreadable>\n")
			continue
		}
		fh := sha256.New()
		_, _ = io.Copy(fh, f)
		_ = f.Close()
		_, _ = fmt.Fprintf(h, "%x\n", fh.Sum(nil))
	}
}

// ComputeCheckFingerprintForCommand returns a package-scoped fingerprint when
// cmd is a scoped `go test` invocation (for example `go test ./internal/foo/...`),
// falling back to ComputeCheckFingerprint for unscoped or unresolvable commands.
func ComputeCheckFingerprintForCommand(dir, cmd string) string {
	scopes := extractGoTestScopes(cmd)
	if len(scopes) == 0 {
		return ComputeCheckFingerprint(dir)
	}
	if fp, ok := computeScopedCheckFingerprint(dir, scopes); ok {
		return fp
	}
	return ComputeCheckFingerprint(dir)
}

func extractGoTestScopes(cmd string) []string {
	fields := strings.Fields(cmd)
	start := -1
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "go" && fields[i+1] == "test" {
			start = i + 2
			break
		}
	}
	if start < 0 {
		return nil
	}
	seen := make(map[string]bool)
	var scopes []string
	for i := start; i < len(fields); i++ {
		token := fields[i]
		if token == "&&" || token == "||" || token == ";" || token == "|" {
			break
		}
		if strings.HasPrefix(token, "-") {
			if !strings.Contains(token, "=") && goTestFlagTakesValue[token] && i+1 < len(fields) {
				i++
			}
			continue
		}
		if !strings.HasPrefix(token, ".") {
			continue
		}
		scope, ok := normalizeScopePath(token)
		if !ok {
			return nil
		}
		if !seen[scope] {
			seen[scope] = true
			scopes = append(scopes, scope)
		}
	}
	sort.Strings(scopes)
	return scopes
}

var goTestFlagTakesValue = map[string]bool{
	"-run":          true,
	"-bench":        true,
	"-tags":         true,
	"-timeout":      true,
	"-coverprofile": true,
	"-covermode":    true,
	"-cpu":          true,
	"-parallel":     true,
	"-p":            true,
	"-o":            true,
	"-exec":         true,
	"-ldflags":      true,
	"-gcflags":      true,
	"-asmflags":     true,
	"-mod":          true,
	"-modfile":      true,
	"-skip":         true,
	"-vet":          true,
	"-count":        true,
	"-benchtime":    true,
	"-benchmem":     false,
	"-list":         true,
	"-outputdir":    true,
}

func normalizeScopePath(arg string) (string, bool) {
	trimmed := strings.TrimSuffix(arg, "/")
	if strings.HasSuffix(arg, "/...") {
		base := strings.TrimSuffix(arg, "/...")
		if base == "" || base == "." || base == "./" || base == "..." {
			return "", false
		}
		trimmed = base
	}
	if trimmed == "..." || trimmed == "./..." {
		return "", false
	}
	trimmed = strings.TrimPrefix(trimmed, "./")
	trimmed = strings.TrimSuffix(trimmed, "/")
	if trimmed == "" || trimmed == "." {
		return ".", true
	}
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return cleaned, true
}

func computeScopedCheckFingerprint(dir string, scopes []string) (string, bool) {
	if len(scopes) == 0 {
		return "", false
	}
	revArgs := []string{"rev-parse"}
	for _, scope := range scopes {
		spec := "HEAD:" + scope
		if scope == "." {
			spec = "HEAD:"
		}
		revArgs = append(revArgs, spec)
	}
	revOut, err := runBoundedGit(dir, revArgs...)
	if err != nil {
		return "", false
	}
	lines := strings.Split(strings.TrimSpace(string(revOut)), "\n")
	if len(lines) != len(scopes) {
		return "", false
	}

	h := sha256.New()
	for i, scope := range scopes {
		treeSHA := strings.TrimSpace(lines[i])
		if treeSHA == "" {
			return "", false
		}
		_, _ = fmt.Fprintf(h, "TREE:%s:%s\n", scope, treeSHA)
	}
	for _, name := range manifestFingerprintFiles {
		absPath := filepath.Join(dir, filepath.FromSlash(name))
		info, statErr := os.Lstat(absPath)
		if statErr != nil || info.IsDir() {
			_, _ = fmt.Fprintf(h, "MANIFEST:%s:<missing>\n", name)
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(absPath)
			_, _ = fmt.Fprintf(h, "MANIFEST:%s:<symlink:%s>\n", name, target)
			continue
		}
		f, openErr := os.Open(absPath)
		if openErr != nil {
			_, _ = fmt.Fprintf(h, "MANIFEST:%s:<unreadable>\n", name)
			continue
		}
		fh := sha256.New()
		_, _ = io.Copy(fh, f)
		_ = f.Close()
		_, _ = fmt.Fprintf(h, "MANIFEST:%s:%x\n", name, fh.Sum(nil))
	}

	statusArgs := []string{"status", "--porcelain", "-z", "--untracked-files=all", "--"}
	statusArgs = append(statusArgs, scopes...)
	statusArgs = append(statusArgs, ":!.takt")
	statusOut, err := runBoundedGit(dir, statusArgs...)
	if err != nil {
		return "", false
	}
	entries := parsePorcelainZEntries(statusOut)
	sort.Strings(entries)
	writePorcelainFingerprint(h, dir, entries)
	return hex.EncodeToString(h.Sum(nil)), true
}

func parsePorcelainZEntries(raw []byte) []string {
	parts := bytes.Split(raw, []byte{0})
	var entries []string
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		if len(p) == 0 {
			continue
		}
		s := string(p)
		entries = append(entries, s)
		if len(s) >= 2 && (s[0] == 'R' || s[0] == 'C') && i+1 < len(parts) {
			i++
			entries = append(entries, "SRC:"+string(parts[i]))
		}
	}
	return entries
}

func checkCacheFilePath(cacheRoot, kind, fingerprint, cmd string, nonTestable bool) string {
	keyInput := fmt.Sprintf("v%d\n%s\n%s\n%s\n%t", checkCacheVersion, kind, fingerprint, strings.TrimSpace(cmd), nonTestable)
	sum := sha256.Sum256([]byte(keyInput))
	return filepath.Join(cacheRoot, ".takt", "cache", "check_"+hex.EncodeToString(sum[:8])+".json")
}

func lookupCheckCache(cacheRoot, kind, fingerprint, cmd string, nonTestable bool) bool {
	if isCheckCacheDisabled() || cacheRoot == "" || fingerprint == "" {
		return false
	}
	path := checkCacheFilePath(cacheRoot, kind, fingerprint, cmd, nonTestable)
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var cached cachedCheckResult
	if err := json.Unmarshal(data, &cached); err != nil {
		return false
	}
	return cached.Version == checkCacheVersion &&
		cached.Kind == kind &&
		cached.Fingerprint == fingerprint &&
		cached.Command == strings.TrimSpace(cmd) &&
		cached.NonTestable == nonTestable
}

func storeCheckCache(cacheRoot, kind, fingerprint, cmd string, nonTestable bool) {
	if isCheckCacheDisabled() || cacheRoot == "" || fingerprint == "" {
		return
	}
	path := checkCacheFilePath(cacheRoot, kind, fingerprint, cmd, nonTestable)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	payload, err := json.Marshal(cachedCheckResult{
		Version:     checkCacheVersion,
		Kind:        kind,
		Fingerprint: fingerprint,
		Command:     strings.TrimSpace(cmd),
		NonTestable: nonTestable,
		CachedAt:    time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "check_*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	_ = os.Rename(tmpPath, path)
}

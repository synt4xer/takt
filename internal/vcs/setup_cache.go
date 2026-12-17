package vcs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/synt4xer/takt/internal/worker"
)

var setupLockfiles = []string{
	"package-lock.json",
	"pnpm-lock.yaml",
	"yarn.lock",
	"bun.lockb",
	"bun.lock",
	"go.sum",
	"Cargo.lock",
	"poetry.lock",
	"uv.lock",
	"Gemfile.lock",
	"composer.lock",
}

const maxSetupCacheEntries = 3

var (
	setupCacheMapMu  sync.Mutex
	setupCacheLocks  = make(map[string]*sync.Mutex)
	setupCacheDiskMu sync.Mutex
)

func setupCacheParent(repoRoot string) string {
	return filepath.Join(repoRoot, ".takt", "cache", "setup")
}

func lockSetupCacheKey(key string) func() {
	setupCacheMapMu.Lock()
	mu, ok := setupCacheLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		setupCacheLocks[key] = mu
	}
	setupCacheMapMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// ComputeSetupCacheKey returns a deterministic SHA-256 prefix for opts.SetupCmd and any
// lockfiles present in wtDir, or ("", false) when no lockfile exists.
func ComputeSetupCacheKey(wtDir, setupCmd string) (string, bool) {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.TrimSpace(setupCmd)))
	_, _ = h.Write([]byte{0})
	found := false
	for _, name := range setupLockfiles {
		data, err := os.ReadFile(filepath.Join(wtDir, name))
		if err != nil {
			continue
		}
		found = true
		_, _ = h.Write([]byte(name))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	if !found {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil))[:24], true
}

func runCachedSetupCmd(ctx context.Context, repoRoot, wtDir string, opts WorktreeOptions) error {
	key, ok := ComputeSetupCacheKey(wtDir, opts.SetupCmd)
	if !ok {
		return execSetupCmd(ctx, wtDir, opts)
	}

	unlock := lockSetupCacheKey(key)
	defer unlock()

	cacheParent := setupCacheParent(repoRoot)
	cacheDir := filepath.Join(cacheParent, key)
	setupCacheDiskMu.Lock()
	if restored, err := restoreSetupCache(cacheDir, wtDir); err == nil && restored {
		_ = evictSetupCacheEntries(cacheParent, maxSetupCacheEntries)
		setupCacheDiskMu.Unlock()
		return nil
	}
	setupCacheDiskMu.Unlock()

	before := listTopLevelEntries(wtDir)
	if err := execSetupCmd(ctx, wtDir, opts); err != nil {
		return err
	}

	after := listTopLevelEntries(wtDir)
	var created []string
	for name := range after {
		if name == ".git" || name == ".agents" || name == ".takt" || before[name] {
			continue
		}
		created = append(created, name)
	}
	if len(created) == 0 {
		return nil
	}

	setupCacheDiskMu.Lock()
	defer setupCacheDiskMu.Unlock()
	if err := os.MkdirAll(cacheParent, 0o755); err != nil {
		return nil
	}
	tmpDir := fmt.Sprintf("%s.tmp-%d", cacheDir, time.Now().UnixNano())
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil
	}
	for _, name := range created {
		src := filepath.Join(wtDir, name)
		dst := filepath.Join(tmpDir, name)
		if err := cloneOrCopyPath(src, dst); err != nil {
			_ = os.RemoveAll(tmpDir)
			return nil
		}
	}
	if err := os.Rename(tmpDir, cacheDir); err != nil {
		_ = os.RemoveAll(cacheDir)
		if retryErr := os.Rename(tmpDir, cacheDir); retryErr != nil {
			_ = os.RemoveAll(tmpDir)
			return nil
		}
	}
	touchSetupCacheEntry(cacheDir)
	_ = evictSetupCacheEntries(cacheParent, maxSetupCacheEntries)
	return nil
}

func execSetupCmd(ctx context.Context, wtDir string, opts WorktreeOptions) error {
	cmd, err := worker.WrapSandboxCmd(ctx, wtDir, opts.Sandbox, "sh", "-c", opts.SetupCmd)
	if err != nil {
		return fmt.Errorf("worktree_setup_cmd sandbox: %w", err)
	}
	cmd.Dir = wtDir
	cmd.Env = worker.SanitizeWorkerEnv(os.Environ(), opts.ExcludeRules, opts.ForceInlineRules)
	worker.ConfigureProcessGroup(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("worktree_setup_cmd %q failed: %w\n%s", opts.SetupCmd, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func listTopLevelEntries(dir string) map[string]bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make(map[string]bool, len(entries))
	for _, e := range entries {
		out[e.Name()] = true
	}
	return out
}

func restoreSetupCache(cacheDir, wtDir string) (bool, error) {
	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) == 0 {
		return false, err
	}
	for _, e := range entries {
		src := filepath.Join(cacheDir, e.Name())
		dst := filepath.Join(wtDir, e.Name())
		if _, statErr := os.Lstat(dst); statErr == nil {
			continue
		}
		if err := cloneOrCopyPath(src, dst); err != nil {
			return false, err
		}
	}
	touchSetupCacheEntry(cacheDir)
	return true, nil
}

func touchSetupCacheEntry(dir string) {
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
}

// evictSetupCacheEntries keeps the keep most recently modified cache directories.
func evictSetupCacheEntries(cacheParent string, keep int) error {
	if keep < 0 {
		keep = 0
	}
	entries, err := os.ReadDir(cacheParent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	type cacheEntry struct {
		name    string
		modTime time.Time
	}
	var dirs []cacheEntry
	for _, e := range entries {
		if !e.IsDir() || strings.Contains(e.Name(), ".tmp-") {
			continue
		}
		info, infoErr := e.Info()
		if infoErr != nil {
			continue
		}
		dirs = append(dirs, cacheEntry{name: e.Name(), modTime: info.ModTime()})
	}
	if len(dirs) <= keep {
		return nil
	}
	for i := 1; i < len(dirs); i++ {
		for j := i; j > 0 && dirs[j].modTime.Before(dirs[j-1].modTime); j-- {
			dirs[j], dirs[j-1] = dirs[j-1], dirs[j]
		}
	}
	var firstErr error
	for _, old := range dirs[:len(dirs)-keep] {
		if rmErr := os.RemoveAll(filepath.Join(cacheParent, old.name)); rmErr != nil && firstErr == nil {
			firstErr = rmErr
		}
	}
	return firstErr
}

func cloneOrCopyPath(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if dstInfo, statErr := os.Lstat(dst); statErr == nil {
		if info.IsDir() {
			if !dstInfo.IsDir() {
				if rmErr := os.Remove(dst); rmErr != nil {
					return rmErr
				}
			} else {
				entries, readErr := os.ReadDir(src)
				if readErr != nil {
					return readErr
				}
				for _, e := range entries {
					if err := cloneOrCopyPath(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
						return err
					}
				}
				return nil
			}
		} else {
			return nil
		}
	} else if !os.IsNotExist(statErr) {
		return statErr
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultGitTimeout)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		if err := exec.CommandContext(ctx, "cp", "-cR", src, dst).Run(); err == nil {
			return nil
		}
	case "linux":
		if err := exec.CommandContext(ctx, "cp", "-a", "--reflink=auto", src, dst).Run(); err == nil {
			return nil
		}
	}
	return CopyPathRecursive(src, dst, info)
}

package vcs

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// DefaultStateLockTimeout bounds blocking waits for the short-lived state flock.
const DefaultStateLockTimeout = 30 * time.Second

var validTaskIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// LockInfo describes the current advisory flock state of a lock file.
type LockInfo struct {
	Held      bool   `json:"held"`
	PID       int    `json:"pid,omitempty"`
	Mode      string `json:"mode,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
	Path      string `json:"path,omitempty"`
	Alive     bool   `json:"alive"`
}

// ValidateTaskID rejects IDs that could escape lock or worktree directories.
func ValidateTaskID(taskID string) error {
	if !validTaskIDPattern.MatchString(taskID) {
		return fmt.Errorf("invalid task ID %q: must match %s", taskID, validTaskIDPattern.String())
	}
	return nil
}

// AcquireOrchestratorLock acquires an exclusive advisory flock on .agents/.orchestrator.lock.
func AcquireOrchestratorLock(repoRoot string) (func(), error) {
	lockPath := filepath.Join(repoRoot, ".agents", ".orchestrator.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir .agents for lock: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another takt instance is running (lock %s): %w", lockPath, err)
	}
	writeLockMeta(f, "exclusive", "")
	return unlockFunc(f), nil
}

// AcquireSharedOrchestratorLock acquires a shared advisory flock on .agents/.orchestrator.lock
// so multiple single-task processes can run while excluding full-DAG exclusive runs.
func AcquireSharedOrchestratorLock(repoRoot string) (func(), error) {
	lockPath := filepath.Join(repoRoot, ".agents", ".orchestrator.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir .agents for lock: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("exclusive takt instance is running (lock %s): %w", lockPath, err)
	}
	return unlockFunc(f), nil
}

// AcquireTaskLock acquires an exclusive advisory flock on .agents/locks/task-<taskID>.lock.
func AcquireTaskLock(repoRoot, taskID string) (func(), error) {
	if err := ValidateTaskID(taskID); err != nil {
		return nil, err
	}
	lockPath := taskLockPath(repoRoot, taskID)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir .agents/locks: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open task lock %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("task %s is already locked (lock %s): %w", taskID, lockPath, err)
	}
	writeLockMeta(f, "task", taskID)
	return unlockFunc(f), nil
}

// WithStateLock runs fn while holding a blocking exclusive flock on .agents/.state.lock.
// It is not re-entrant: callers must not invoke WithStateLock inside fn.
func WithStateLock(repoRoot string, timeout time.Duration, fn func() error) error {
	if timeout <= 0 {
		timeout = DefaultStateLockTimeout
	}
	lockPath := filepath.Join(repoRoot, ".agents", ".state.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return fmt.Errorf("mkdir .agents for state lock: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("open state lock %s: %w", lockPath, err)
	}
	deadline := time.Now().Add(timeout)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return fmt.Errorf("flock state lock %s: %w", lockPath, err)
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return fmt.Errorf("timed out waiting for state lock %s after %s", lockPath, timeout)
		}
		time.Sleep(15 * time.Millisecond)
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}()
	return fn()
}

// InspectOrchestratorLock probes .agents/.orchestrator.lock without disturbing holders.
func InspectOrchestratorLock(repoRoot string) LockInfo {
	return inspectLockFile(filepath.Join(repoRoot, ".agents", ".orchestrator.lock"))
}

// InspectTaskLock probes .agents/locks/task-<taskID>.lock without disturbing holders.
func InspectTaskLock(repoRoot, taskID string) LockInfo {
	if err := ValidateTaskID(taskID); err != nil {
		return LockInfo{}
	}
	return inspectLockFile(taskLockPath(repoRoot, taskID))
}

// IsPIDAlive reports whether a process with pid exists on the local host.
func IsPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func taskLockPath(repoRoot, taskID string) string {
	return filepath.Join(repoRoot, ".agents", "locks", "task-"+taskID+".lock")
}

func unlockFunc(f *os.File) func() {
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

func writeLockMeta(f *os.File, mode, taskID string) {
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "pid=%d\nmode=%s\nstarted_at=%s\n", os.Getpid(), mode, time.Now().UTC().Format(time.RFC3339))
	if taskID != "" {
		_, _ = fmt.Fprintf(f, "task_id=%s\n", taskID)
	}
	_ = f.Sync()
}

func inspectLockFile(lockPath string) LockInfo {
	info := LockInfo{Path: lockPath}
	f, err := os.OpenFile(lockPath, os.O_RDONLY, 0)
	if err != nil {
		return info
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return info
	} else if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
		return info
	}

	info.Held = true
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(scanner.Text()), "=")
		if !ok {
			continue
		}
		switch k {
		case "pid":
			if pid, convErr := strconv.Atoi(v); convErr == nil {
				info.PID = pid
				info.Alive = IsPIDAlive(pid)
			}
		case "mode":
			info.Mode = v
		case "started_at":
			info.StartedAt = v
		}
	}
	return info
}

package vcs

import (
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateTaskID(t *testing.T) {
	valid := []string{"T1", "task-01", "auth.v2_fix", "a"}
	for _, id := range valid {
		if err := ValidateTaskID(id); err != nil {
			t.Errorf("ValidateTaskID(%q) unexpected error: %v", id, err)
		}
	}
	invalid := []string{"", ".", "..", "../escape", "a/b", "a\\b", "bad id", "-leading"}
	for _, id := range invalid {
		if err := ValidateTaskID(id); err == nil {
			t.Errorf("ValidateTaskID(%q) expected error, got nil", id)
		}
	}
}

func TestSharedAndExclusiveOrchestratorLocks(t *testing.T) {
	repo := t.TempDir()

	unlock1, err := AcquireSharedOrchestratorLock(repo)
	if err != nil {
		t.Fatalf("first shared lock: %v", err)
	}
	unlock2, err := AcquireSharedOrchestratorLock(repo)
	if err != nil {
		t.Fatalf("second shared lock should succeed: %v", err)
	}
	if _, err := AcquireOrchestratorLock(repo); err == nil {
		t.Fatal("exclusive lock should fail while shared locks are held")
	}

	unlock1()
	if _, err := AcquireOrchestratorLock(repo); err == nil {
		t.Fatal("exclusive lock should fail while one shared lock remains")
	}
	unlock2()

	unlockEx, err := AcquireOrchestratorLock(repo)
	if err != nil {
		t.Fatalf("exclusive lock after shared unlock: %v", err)
	}
	if _, err := AcquireSharedOrchestratorLock(repo); err == nil {
		t.Fatal("shared lock should fail while exclusive lock is held")
	}
	info := InspectOrchestratorLock(repo)
	if !info.Held || info.PID != os.Getpid() || !info.Alive || info.Mode != "exclusive" {
		t.Fatalf("unexpected lock info: %+v", info)
	}
	unlockEx()

	after := InspectOrchestratorLock(repo)
	if after.Held {
		t.Fatalf("expected unlocked info after release, got %+v", after)
	}
}

func TestAcquireTaskLock(t *testing.T) {
	repo := t.TempDir()

	unlockA, err := AcquireTaskLock(repo, "T1")
	if err != nil {
		t.Fatalf("lock T1: %v", err)
	}
	if _, err := AcquireTaskLock(repo, "T1"); err == nil {
		t.Fatal("duplicate lock on T1 should fail")
	}
	unlockB, err := AcquireTaskLock(repo, "T2")
	if err != nil {
		t.Fatalf("lock T2 while T1 held: %v", err)
	}
	info := InspectTaskLock(repo, "T1")
	if !info.Held || info.PID != os.Getpid() || !info.Alive {
		t.Fatalf("unexpected T1 lock info: %+v", info)
	}

	unlockA()
	unlockB()

	unlockA2, err := AcquireTaskLock(repo, "T1")
	if err != nil {
		t.Fatalf("re-lock T1 after unlock: %v", err)
	}
	unlockA2()
}

func TestWithStateLockSerializesAndTimesOut(t *testing.T) {
	repo := t.TempDir()
	var active atomic.Int32
	var maxActive atomic.Int32
	var wg sync.WaitGroup

	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := WithStateLock(repo, 2*time.Second, func() error {
				cur := active.Add(1)
				for {
					prev := maxActive.Load()
					if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(25 * time.Millisecond)
				active.Add(-1)
				return nil
			})
			if err != nil {
				t.Errorf("WithStateLock: %v", err)
			}
		}()
	}
	wg.Wait()
	if maxActive.Load() != 1 {
		t.Fatalf("expected max concurrency 1, got %d", maxActive.Load())
	}

	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = WithStateLock(repo, time.Second, func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	err := WithStateLock(repo, 60*time.Millisecond, func() error { return nil })
	close(release)
	<-done
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}

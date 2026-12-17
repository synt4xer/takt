package vcs

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestAcquireOrchestratorLock(t *testing.T) {
	repo := t.TempDir()
	unlock, err := AcquireOrchestratorLock(repo)
	if err != nil {
		t.Fatalf("AcquireOrchestratorLock: %v", err)
	}
	if _, err := AcquireOrchestratorLock(repo); err == nil {
		t.Fatal("expected second AcquireOrchestratorLock to fail while lock is held")
	}
	unlock()

	unlock2, err := AcquireOrchestratorLock(repo)
	if err != nil {
		t.Fatalf("AcquireOrchestratorLock after unlock: %v", err)
	}
	unlock2()
}

func TestInspectWorktreeChanges_TableDriven(t *testing.T) {
	t.Run("zero changes returns error", func(t *testing.T) {
		repo := initVCSTestRepo(t)
		_, _, err := InspectWorktreeChanges(repo, []string{"base.txt"})
		if err == nil || !strings.Contains(err.Error(), "zero writable changes") {
			t.Fatalf("expected zero writable changes error, got %v", err)
		}
	})

	t.Run("in-scope modification and deletion succeed", func(t *testing.T) {
		repo := initVCSTestRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "allowed.txt"), []byte("new\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(repo, "base.txt")); err != nil {
			t.Fatal(err)
		}
		changed, deleted, err := InspectWorktreeChanges(repo, []string{"allowed.txt", "base.txt"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(changed) != 2 || !deleted["base.txt"] {
			t.Fatalf("unexpected changed=%v deleted=%v", changed, deleted)
		}
	})

	t.Run("out-of-scope modification returns error", func(t *testing.T) {
		repo := initVCSTestRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "secret.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := InspectWorktreeChanges(repo, []string{"allowed.txt"})
		if err == nil || !strings.Contains(err.Error(), "out-of-scope") {
			t.Fatalf("expected out-of-scope error, got %v", err)
		}
	})
}

func TestProbeGoEmbedWarnings(t *testing.T) {
	repo := initVCSTestRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "dist", "bundle.js"), []byte("console.log(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "embed.go"), []byte("package main\n//go:embed dist/bundle.js\nvar x string\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	warns := ProbeGoEmbedWarnings(repo, nil)
	if len(warns) != 1 || !strings.Contains(warns[0], "dist/bundle.js") {
		t.Fatalf("expected 1 embed warning for dist/bundle.js, got %v", warns)
	}
	if covered := ProbeGoEmbedWarnings(repo, []string{"dist"}); len(covered) != 0 {
		t.Fatalf("expected 0 warnings when dist is in worktree_copies, got %v", covered)
	}
}

func TestCleanWorktreeWithLockConcurrent(t *testing.T) {
	repo := initVCSTestRepo(t)
	var gitLock sync.Mutex
	ids := []string{"C1", "C2", "C3"}
	for _, id := range ids {
		if _, err := PrepareWorktree(repo, WorktreeOptions{TaskID: id, GitLock: &gitLock}); err != nil {
			t.Fatalf("PrepareWorktree %s: %v", id, err)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(ids))
	cleaned := make(chan string, len(ids))
	for _, id := range ids {
		wg.Add(1)
		go func(taskID string) {
			defer wg.Done()
			if err := CleanWorktreeWithLock(repo, taskID, &gitLock, func(s string) {
				cleaned <- s
			}); err != nil {
				errs <- err
			}
		}(id)
	}
	wg.Wait()
	close(errs)
	close(cleaned)

	for err := range errs {
		t.Fatalf("CleanWorktreeWithLock failed: %v", err)
	}
	var count int
	for range cleaned {
		count++
	}
	if count != len(ids) {
		t.Fatalf("expected %d onClean callbacks, got %d", len(ids), count)
	}
	for _, id := range ids {
		if _, err := os.Stat(filepath.Join(repo, ".worktrees", id)); !os.IsNotExist(err) {
			t.Fatalf("expected .worktrees/%s removed, stat err=%v", id, err)
		}
		if err := GitRun(repo, "show-ref", "--verify", "--quiet", "refs/heads/wt/"+id); err == nil {
			t.Fatalf("expected branch wt/%s deleted", id)
		}
	}
}

func TestCopyPathRecursiveDepth_TableDriven(t *testing.T) {
	resolved := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	type fixture struct {
		src, dst, root string
		info           os.FileInfo
		depth          int
		errWant        string
		verify         func(t *testing.T, dst string)
	}
	cases := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{
			name: "max depth exceeded",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				src := filepath.Join(root, "file.txt")
				if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(src)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{src: src, dst: filepath.Join(root, "dst"), root: resolved(root), info: info, depth: maxCopyDepth + 1, errWant: "exceeded max depth"}
			},
		},
		{
			name: "broken symlink returns resolve error",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				sub := filepath.Join(root, "sub")
				if err := os.MkdirAll(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(sub, "missing.txt"), filepath.Join(sub, "broken.txt")); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(sub)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{src: sub, dst: filepath.Join(root, "dst"), root: resolved(sub), info: info, errWant: "resolve symlink"}
			},
		},
		{
			name: "symlink escaping root rejected",
			setup: func(t *testing.T) fixture {
				outside := filepath.Join(t.TempDir(), "secret.txt")
				if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
					t.Fatal(err)
				}
				root := t.TempDir()
				sub := filepath.Join(root, "sub")
				if err := os.MkdirAll(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(sub, "escape.txt")); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(sub)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{src: sub, dst: filepath.Join(root, "dst"), root: resolved(sub), info: info, errWant: "escapes repository boundary"}
			},
		},
		{
			name: "symlink inside root is followed",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				sub := filepath.Join(root, "sub")
				if err := os.MkdirAll(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(sub, "target.txt")
				if err := os.WriteFile(target, []byte("inside-target"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(sub, "link.txt")); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(sub)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{
					src: sub, dst: filepath.Join(root, "dst"), root: resolved(sub), info: info,
					verify: func(t *testing.T, dst string) {
						data, err := os.ReadFile(filepath.Join(dst, "link.txt"))
						if err != nil || string(data) != "inside-target" {
							t.Fatalf("link.txt = %q err=%v", string(data), err)
						}
					},
				}
			},
		},
		{
			name: "directory replaces blocking file at destination",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				src := filepath.Join(root, "src")
				if err := os.MkdirAll(src, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(src, "app.txt"), []byte("app"), 0o644); err != nil {
					t.Fatal(err)
				}
				dst := filepath.Join(root, "dst")
				if err := os.WriteFile(dst, []byte("blocking"), 0o644); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(src)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{
					src: src, dst: dst, root: resolved(src), info: info,
					verify: func(t *testing.T, dst string) {
						di, err := os.Stat(dst)
						if err != nil || !di.IsDir() {
							t.Fatalf("expected dst directory, info=%v err=%v", di, err)
						}
						data, err := os.ReadFile(filepath.Join(dst, "app.txt"))
						if err != nil || string(data) != "app" {
							t.Fatalf("app.txt = %q err=%v", string(data), err)
						}
					},
				}
			},
		},
		{
			name: "existing destination file is skipped",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				src := filepath.Join(root, "src.txt")
				if err := os.WriteFile(src, []byte("new"), 0o644); err != nil {
					t.Fatal(err)
				}
				dst := filepath.Join(root, "dst.txt")
				if err := os.WriteFile(dst, []byte("old"), 0o644); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(src)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{
					src: src, dst: dst, root: resolved(root), info: info,
					verify: func(t *testing.T, dst string) {
						data, err := os.ReadFile(dst)
						if err != nil || string(data) != "old" {
							t.Fatalf("expected existing file preserved, got %q err=%v", string(data), err)
						}
					},
				}
			},
		},
		{
			name: "nested destination parents are created",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				src := filepath.Join(root, "file.txt")
				if err := os.WriteFile(src, []byte("nested"), 0o644); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(src)
				if err != nil {
					t.Fatal(err)
				}
				return fixture{
					src: src, dst: filepath.Join(root, "new", "sub", "out.txt"), root: resolved(root), info: info,
					verify: func(t *testing.T, dst string) {
						data, err := os.ReadFile(dst)
						if err != nil || string(data) != "nested" {
							t.Fatalf("nested file = %q err=%v", string(data), err)
						}
					},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := tc.setup(t)
			err := copyPathRecursiveDepth(fx.src, fx.dst, fx.info, fx.depth, fx.root)
			if fx.errWant != "" {
				if err == nil || !strings.Contains(err.Error(), fx.errWant) {
					t.Fatalf("expected error containing %q, got %v", fx.errWant, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("copyPathRecursiveDepth: %v", err)
			}
			if fx.verify != nil {
				fx.verify(t, fx.dst)
			}
		})
	}
}

func TestCopyWorktreeAssetsRejectsSymlinkEscape(t *testing.T) {
	repo := t.TempDir()
	wt := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	assets := filepath.Join(repo, "assets")
	if err := os.MkdirAll(assets, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(assets, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := CopyWorktreeAssets(repo, wt, []string{"assets"}); err == nil || !strings.Contains(err.Error(), "escapes repository boundary") {
		t.Fatalf("expected symlink escape error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, "assets", "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected escaping asset not copied, stat err=%v", err)
	}
}

package vcs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCloneOrCopyPath(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src-dir")
	if err := os.MkdirAll(filepath.Join(srcDir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "nested", "data.txt"), []byte("hello cache"), 0o644); err != nil {
		t.Fatal(err)
	}

	dstDir := filepath.Join(tmp, "dst-dir")
	if err := cloneOrCopyPath(srcDir, dstDir); err != nil {
		t.Fatalf("cloneOrCopyPath dir failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "nested", "data.txt"))
	if err != nil || string(got) != "hello cache" {
		t.Fatalf("unexpected copied content: %q (err=%v)", string(got), err)
	}

	if err := cloneOrCopyPath(filepath.Join(tmp, "does-not-exist"), filepath.Join(tmp, "unused")); err == nil {
		t.Fatal("expected error for missing source path")
	}
}

func TestCloneOrCopyPath_TableDriven(t *testing.T) {
	type testCase struct {
		name    string
		setup   func(t *testing.T) (src, dst string)
		wantErr bool
		verify  func(t *testing.T, dst string)
	}
	writeDir := func(t *testing.T, root, name string) string {
		src := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(src, "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "nested", "data.txt"), []byte("hello cache"), 0o644); err != nil {
			t.Fatal(err)
		}
		return src
	}
	cases := []testCase{
		{
			name: "copies directory",
			setup: func(t *testing.T) (string, string) {
				root := t.TempDir()
				return writeDir(t, root, "src-dir"), filepath.Join(root, "dst-dir")
			},
			verify: func(t *testing.T, dst string) {
				data, err := os.ReadFile(filepath.Join(dst, "nested", "data.txt"))
				if err != nil || string(data) != "hello cache" {
					t.Fatalf("copied content = %q err=%v", string(data), err)
				}
			},
		},
		{
			name: "copies file",
			setup: func(t *testing.T) (string, string) {
				root := t.TempDir()
				src := filepath.Join(root, "src.txt")
				if err := os.WriteFile(src, []byte("file cache"), 0o644); err != nil {
					t.Fatal(err)
				}
				return src, filepath.Join(root, "dst.txt")
			},
			verify: func(t *testing.T, dst string) {
				data, err := os.ReadFile(dst)
				if err != nil || string(data) != "file cache" {
					t.Fatalf("copied content = %q err=%v", string(data), err)
				}
			},
		},
		{
			name: "falls back to recursive copy when parent missing",
			setup: func(t *testing.T) (string, string) {
				root := t.TempDir()
				return writeDir(t, root, "src-fallback"), filepath.Join(root, "missing-parent", "dst-fallback")
			},
			verify: func(t *testing.T, dst string) {
				data, err := os.ReadFile(filepath.Join(dst, "nested", "data.txt"))
				if err != nil || string(data) != "hello cache" {
					t.Fatalf("fallback copied content = %q err=%v", string(data), err)
				}
			},
		},
		{
			name: "file fallback creates missing parent",
			setup: func(t *testing.T) (string, string) {
				root := t.TempDir()
				src := filepath.Join(root, "src-file-fallback.txt")
				if err := os.WriteFile(src, []byte("file fallback"), 0o644); err != nil {
					t.Fatal(err)
				}
				return src, filepath.Join(root, "missing-parent-file", "dst-file-fallback.txt")
			},
			verify: func(t *testing.T, dst string) {
				data, err := os.ReadFile(dst)
				if err != nil || string(data) != "file fallback" {
					t.Fatalf("fallback file content = %q err=%v", string(data), err)
				}
			},
		},
		{
			name: "missing source returns error",
			setup: func(t *testing.T) (string, string) {
				root := t.TempDir()
				return filepath.Join(root, "does-not-exist"), filepath.Join(root, "unused")
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := tc.setup(t)
			err := cloneOrCopyPath(src, dst)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error for missing source path")
				}
				return
			}
			if err != nil {
				t.Fatalf("cloneOrCopyPath: %v", err)
			}
			if tc.verify != nil {
				tc.verify(t, dst)
			}
		})
	}
}

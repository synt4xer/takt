package gate

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
)

func TestDetectProjectLanguagesAndInferTargetedChecks(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"go.mod", "package.json", "tsconfig.json", "pyproject.toml", "Cargo.toml"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	profiles := DetectProjectLanguages(dir, []string{"pkg/foo.go", "src/app.ts", "tests/test_app.py", "src/lib.rs"})
	for _, expected := range []LanguageProfile{ProfileGo, ProfileTSJS, ProfilePython, ProfileRust} {
		if !slices.Contains(profiles, expected) {
			t.Fatalf("expected profile %s in %v", expected, profiles)
		}
	}

	checks := InferTargetedChecks(dir, []string{"pkg/foo.go", "src/app.ts", "tests/test_app.py", "src/lib.rs"})
	joined := strings.Join(checks, " | ")
	for _, want := range []string{"go test ./pkg", "npx tsc --noEmit", "npm test", "pytest tests/test_app.py", "cargo test"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected inferred check %q in %q", want, joined)
		}
	}
}

func TestVerifyMultiLangDiffSemanticsTSJS(t *testing.T) {
	dir := initTempGitRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"app"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src/math.ts"), []byte("export function add(a: number, b: number) {\n  return a + b;\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	task := plan.Task{ID: "T1", WritableFiles: []string{"src/"}}
	err := VerifyMultiLangDiffSemantics(dir, task, []string{"src/math.ts"}, map[string]bool{})
	if err == nil || !strings.Contains(err.Error(), "TS/JS") {
		t.Fatalf("expected TS/JS test requirement error, got %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "src/math.test.ts"), []byte("test('add', () => {})\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyMultiLangDiffSemantics(dir, task, []string{"src/math.ts", "src/math.test.ts"}, map[string]bool{}); err != nil {
		t.Fatalf("expected pass when TS/JS test file changed, got %v", err)
	}
}

func TestVerifyMultiLangDiffSemanticsPython(t *testing.T) {
	dir := initTempGitRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[project]\nname='x'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("def greet(name):\n    return f'hi {name}'\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	task := plan.Task{ID: "T2", WritableFiles: []string{"app.py", "test_*.py"}}
	err := VerifyMultiLangDiffSemantics(dir, task, []string{"app.py"}, map[string]bool{})
	if err == nil || !strings.Contains(err.Error(), "Python") {
		t.Fatalf("expected Python test requirement error, got %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "test_app.py"), []byte("def test_greet():\n    assert True\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyMultiLangDiffSemantics(dir, task, []string{"app.py", "test_app.py"}, map[string]bool{}); err != nil {
		t.Fatalf("expected pass when Python test file changed, got %v", err)
	}
}

func TestVerifyMultiLangDiffSemanticsRust(t *testing.T) {
	dir := initTempGitRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname='x'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src/lib.rs"), []byte("pub fn sum(a: i32, b: i32) -> i32 {\n    a + b\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	task := plan.Task{ID: "T3", WritableFiles: []string{"src/"}}
	err := VerifyMultiLangDiffSemantics(dir, task, []string{"src/lib.rs"}, map[string]bool{})
	if err == nil || !strings.Contains(err.Error(), "Rust") {
		t.Fatalf("expected Rust test requirement error, got %v", err)
	}

	withTest := "pub fn sum(a: i32, b: i32) -> i32 {\n    a + b\n}\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn it_works() { assert_eq!(super::sum(1, 2), 3); }\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "src/lib.rs"), []byte(withTest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyMultiLangDiffSemantics(dir, task, []string{"src/lib.rs"}, map[string]bool{}); err != nil {
		t.Fatalf("expected pass when Rust #[test] is in diff, got %v", err)
	}
}

func TestRunLanguageFormattersGracefulSkipAndFakeTool(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.rs"), []byte("fn main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"a.rs"}, map[string]bool{}); err != nil {
		t.Fatalf("expected graceful skip when tools absent, got %v", err)
	}

	binDir := t.TempDir()
	marker := filepath.Join(dir, "rustfmt.ran")
	script := "#!/bin/sh\necho \"$@\" > " + marker + "\n"
	if err := os.WriteFile(filepath.Join(binDir, "rustfmt"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"a.rs"}, map[string]bool{}); err != nil {
		t.Fatalf("expected fake rustfmt to succeed, got %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected rustfmt marker file to be created: %v", err)
	}
}

func TestRunLanguageFormattersGoimportsAndRuffFix(t *testing.T) {
	writeFakeTool := func(t *testing.T, dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("graceful skip missing goimports and ruff", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("PATH", t.TempDir())
		for _, f := range []string{"main.go", "app.py"} {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"main.go", "app.py"}, map[string]bool{}); err != nil {
			t.Fatalf("expected graceful skip, got %v", err)
		}
	})

	t.Run("goimports invoked with -w", func(t *testing.T) {
		dir := t.TempDir()
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		marker := filepath.Join(dir, "goimports.args")
		writeFakeTool(t, binDir, "goimports", "echo \"$@\" > "+marker)
		writeFakeTool(t, binDir, "python3", "exit 0")
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"main.go"}, map[string]bool{}); err != nil {
			t.Fatalf("expected goimports pass, got %v", err)
		}
		data, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("expected goimports marker: %v", err)
		}
		if !strings.Contains(string(data), "-w") || !strings.Contains(string(data), "main.go") {
			t.Fatalf("unexpected goimports args: %s", data)
		}
	})

	t.Run("ruff check --fix invoked", func(t *testing.T) {
		dir := t.TempDir()
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		marker := filepath.Join(dir, "ruff.args")
		writeFakeTool(t, binDir, "ruff", "echo \"$@\" >> "+marker+"; exit 0")
		writeFakeTool(t, binDir, "python3", "exit 0")
		if err := os.WriteFile(filepath.Join(dir, "app.py"), []byte("x=1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"app.py"}, map[string]bool{}); err != nil {
			t.Fatalf("expected ruff pass, got %v", err)
		}
		data, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("expected ruff marker: %v", err)
		}
		if !strings.Contains(string(data), "check --fix") {
			t.Fatalf("expected ruff check --fix invocation, got: %s", data)
		}
	})

	t.Run("ruff check --fix failure reported", func(t *testing.T) {
		dir := t.TempDir()
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		writeFakeTool(t, binDir, "ruff", "case \"$1\" in check) echo lint >&2; exit 1;; *) exit 0;; esac")
		writeFakeTool(t, binDir, "python3", "exit 0")
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"app.py"}, map[string]bool{}); err == nil || !strings.Contains(err.Error(), "ruff check --fix failed") {
			t.Fatalf("expected ruff check failure, got %v", err)
		}
	})
}

func TestResolveTool(t *testing.T) {
	wtDir := t.TempDir()
	binDir := t.TempDir()

	localBinDir := filepath.Join(wtDir, "node_modules", ".bin")
	if err := os.MkdirAll(localBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	localTool := filepath.Join(localBinDir, "eslint")
	if err := os.WriteFile(localTool, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(localBinDir, "dir-only"), 0o755); err != nil {
		t.Fatal(err)
	}

	pathTool := filepath.Join(binDir, "prettier")
	if err := os.WriteFile(pathTool, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	cases := []struct {
		name string
		tool string
		want string
	}{
		{name: "local node_modules binary", tool: "eslint", want: localTool},
		{name: "local directory ignored when not in PATH", tool: "dir-only", want: ""},
		{name: "fallback to PATH", tool: "prettier", want: pathTool},
		{name: "missing tool", tool: "nonexistent-tool-xyz", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveTool(wtDir, tc.tool)
			if got != tc.want {
				t.Fatalf("resolveTool(%q) = %q, want %q", tc.tool, got, tc.want)
			}
		})
	}
}

func TestRunLanguageFormattersAndSyntax_MultiLangAndErrors(t *testing.T) {
	writeFakeTool := func(t *testing.T, dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("deleted files skipped", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("PATH", t.TempDir())
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"gone.ts", "gone.py", "gone.rs"}, map[string]bool{"gone.ts": true, "gone.py": true, "gone.rs": true}); err != nil {
			t.Fatalf("expected nil for deleted files, got %v", err)
		}
	})

	t.Run("prettier success and failure", func(t *testing.T) {
		dir := t.TempDir()
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		writeFakeTool(t, binDir, "prettier", "exit 0")
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"a.ts", "b.jsx"}, map[string]bool{}); err != nil {
			t.Fatalf("expected prettier pass, got %v", err)
		}
		writeFakeTool(t, binDir, "prettier", "echo bad syntax >&2; exit 1")
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"a.tsx"}, map[string]bool{}); err == nil || !strings.Contains(err.Error(), "prettier failed") {
			t.Fatalf("expected prettier failure, got %v", err)
		}
	})

	t.Run("node fallback success and failure", func(t *testing.T) {
		dir := t.TempDir()
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		writeFakeTool(t, binDir, "node", "exit 0")
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"a.js", "b.mjs", "c.jsx"}, map[string]bool{}); err != nil {
			t.Fatalf("expected node --check pass, got %v", err)
		}
		writeFakeTool(t, binDir, "node", "echo syntax err >&2; exit 1")
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"a.cjs"}, map[string]bool{}); err == nil || !strings.Contains(err.Error(), "node --check a.cjs failed") {
			t.Fatalf("expected node --check failure, got %v", err)
		}
	})

	t.Run("python ruff black and py_compile", func(t *testing.T) {
		dir := t.TempDir()
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		writeFakeTool(t, binDir, "ruff", "exit 0")
		writeFakeTool(t, binDir, "python3", "exit 0")
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"app.py"}, map[string]bool{}); err != nil {
			t.Fatalf("expected ruff+python3 pass, got %v", err)
		}

		writeFakeTool(t, binDir, "ruff", "exit 1")
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"app.py"}, map[string]bool{}); err == nil || !strings.Contains(err.Error(), "ruff format failed") {
			t.Fatalf("expected ruff failure, got %v", err)
		}

		// Remove ruff to exercise black fallback and python3 failure
		_ = os.Remove(filepath.Join(binDir, "ruff"))
		writeFakeTool(t, binDir, "black", "exit 0")
		writeFakeTool(t, binDir, "python3", "exit 1")
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"app.py"}, map[string]bool{}); err == nil || !strings.Contains(err.Error(), "python3 -m py_compile failed") {
			t.Fatalf("expected py_compile failure, got %v", err)
		}

		writeFakeTool(t, binDir, "black", "exit 1")
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"app.py"}, map[string]bool{}); err == nil || !strings.Contains(err.Error(), "black failed") {
			t.Fatalf("expected black failure, got %v", err)
		}
	})

	t.Run("rustfmt failure", func(t *testing.T) {
		dir := t.TempDir()
		binDir := t.TempDir()
		t.Setenv("PATH", binDir)
		writeFakeTool(t, binDir, "rustfmt", "exit 1")
		if err := RunLanguageFormattersAndSyntax(context.Background(), dir, []string{"lib.rs"}, map[string]bool{}); err == nil || !strings.Contains(err.Error(), "rustfmt failed") {
			t.Fatalf("expected rustfmt failure, got %v", err)
		}
	})
}

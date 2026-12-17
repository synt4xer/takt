package gate

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
)

// LanguageProfile identifies a supported language toolchain profile in a repository.
type LanguageProfile string

const (
	ProfileGo     LanguageProfile = "go"
	ProfileTSJS   LanguageProfile = "tsjs"
	ProfilePython LanguageProfile = "python"
	ProfileRust   LanguageProfile = "rust"
)

var (
	addedTSJSFuncRegex = regexp.MustCompile(`^\+\s*(?:export\s+)?(?:async\s+)?function\s+[A-Za-z_$][A-Za-z0-9_$]*\s*\(`)
	addedPyFuncRegex   = regexp.MustCompile(`^\+\s*(?:async\s+)?def\s+[A-Za-z_][A-Za-z0-9_]*\s*\(`)
	addedRustFuncRegex = regexp.MustCompile(`^\+\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?fn\s+[A-Za-z_][A-Za-z0-9_]*\s*[(<]`)
)

// DetectProjectLanguages returns detected language profiles in wtDir based on
// manifest files and changed file extensions.
func DetectProjectLanguages(wtDir string, changed []string) []LanguageProfile {
	seen := make(map[LanguageProfile]bool)
	var profiles []LanguageProfile
	add := func(p LanguageProfile) {
		if !seen[p] {
			seen[p] = true
			profiles = append(profiles, p)
		}
	}

	if fileExists(filepath.Join(wtDir, "go.mod")) {
		add(ProfileGo)
	}
	if fileExists(filepath.Join(wtDir, "package.json")) || fileExists(filepath.Join(wtDir, "tsconfig.json")) {
		add(ProfileTSJS)
	}
	if fileExists(filepath.Join(wtDir, "pyproject.toml")) || fileExists(filepath.Join(wtDir, "setup.py")) || fileExists(filepath.Join(wtDir, "requirements.txt")) {
		add(ProfilePython)
	}
	if fileExists(filepath.Join(wtDir, "Cargo.toml")) {
		add(ProfileRust)
	}

	for _, f := range changed {
		ext := strings.ToLower(filepath.Ext(f))
		switch ext {
		case ".go":
			add(ProfileGo)
		case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
			add(ProfileTSJS)
		case ".py":
			add(ProfilePython)
		case ".rs":
			add(ProfileRust)
		}
	}
	return profiles
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

// RunLanguageFormattersAndSyntax runs available formatters and syntax checks
// for changed non-Go files, gracefully skipping tools that are not installed.
func RunLanguageFormattersAndSyntax(ctx context.Context, wtDir string, changed []string, deleted map[string]bool) error {
	var goFiles, tsjsFiles, jsSyntaxFiles, pyFiles, rsFiles []string
	for _, f := range changed {
		if deleted[f] {
			continue
		}
		ext := strings.ToLower(filepath.Ext(f))
		switch ext {
		case ".go":
			goFiles = append(goFiles, f)
		case ".ts", ".tsx":
			tsjsFiles = append(tsjsFiles, f)
		case ".js", ".jsx", ".mjs", ".cjs":
			tsjsFiles = append(tsjsFiles, f)
			if ext != ".jsx" {
				jsSyntaxFiles = append(jsSyntaxFiles, f)
			}
		case ".py":
			pyFiles = append(pyFiles, f)
		case ".rs":
			rsFiles = append(rsFiles, f)
		}
	}

	if len(goFiles) > 0 {
		if goimports, err := exec.LookPath("goimports"); err == nil {
			args := append([]string{"-w"}, goFiles...)
			if err := runTool(ctx, wtDir, goimports, args...); err != nil {
				return fmt.Errorf("goimports failed: %w", err)
			}
		}
	}

	if len(tsjsFiles) > 0 {
		if prettier := resolveTool(wtDir, "prettier"); prettier != "" {
			args := append([]string{"--write"}, tsjsFiles...)
			if err := runTool(ctx, wtDir, prettier, args...); err != nil {
				return fmt.Errorf("prettier failed: %w", err)
			}
		} else if len(jsSyntaxFiles) > 0 {
			if nodeBin, err := exec.LookPath("node"); err == nil {
				for _, f := range jsSyntaxFiles {
					if err := runTool(ctx, wtDir, nodeBin, "--check", f); err != nil {
						return fmt.Errorf("node --check %s failed: %w", f, err)
					}
				}
			}
		}
	}

	if len(pyFiles) > 0 {
		if ruff, err := exec.LookPath("ruff"); err == nil {
			checkErr := runTool(ctx, wtDir, ruff, append([]string{"check", "--fix"}, pyFiles...)...)
			args := append([]string{"format"}, pyFiles...)
			if err := runTool(ctx, wtDir, ruff, args...); err != nil {
				return fmt.Errorf("ruff format failed: %w", err)
			}
			if checkErr != nil {
				return fmt.Errorf("ruff check --fix failed: %w", checkErr)
			}
		} else if black, err := exec.LookPath("black"); err == nil {
			args := append([]string{"-q"}, pyFiles...)
			if err := runTool(ctx, wtDir, black, args...); err != nil {
				return fmt.Errorf("black failed: %w", err)
			}
		}
		if pyBin, err := exec.LookPath("python3"); err == nil {
			args := append([]string{"-m", "py_compile"}, pyFiles...)
			if err := runTool(ctx, wtDir, pyBin, args...); err != nil {
				return fmt.Errorf("python3 -m py_compile failed: %w", err)
			}
		}
	}

	if len(rsFiles) > 0 {
		if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
			if err := runTool(ctx, wtDir, rustfmt, rsFiles...); err != nil {
				return fmt.Errorf("rustfmt failed: %w", err)
			}
		}
	}

	return nil
}

func resolveTool(wtDir, name string) string {
	local := filepath.Join(wtDir, "node_modules", ".bin", name)
	if info, err := os.Stat(local); err == nil && !info.IsDir() {
		return local
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

func runTool(ctx context.Context, dir, bin string, args ...string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	ConfigureProcessGroup(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, TrimTailLines(string(out), maxErrorTailLines))
	}
	return nil
}

// VerifyMultiLangDiffSemantics verifies behavioral test coverage for Go, TS/JS, Python, and Rust diffs.
func VerifyMultiLangDiffSemantics(wtDir string, t plan.Task, changed []string, deleted map[string]bool) error {
	if err := VerifyGoDiffSemantics(wtDir, t, changed, deleted); err != nil {
		return err
	}
	if err := verifyTSJSDiffSemantics(wtDir, t, changed, deleted); err != nil {
		return err
	}
	if err := verifyPythonDiffSemantics(wtDir, t, changed, deleted); err != nil {
		return err
	}
	if err := verifyRustDiffSemantics(wtDir, t, changed, deleted); err != nil {
		return err
	}
	return nil
}

func verifyTSJSDiffSemantics(wtDir string, t plan.Task, changed []string, deleted map[string]bool) error {
	if !fileExists(filepath.Join(wtDir, "package.json")) && !fileExists(filepath.Join(wtDir, "tsconfig.json")) {
		return nil
	}
	var nonTest []string
	hasTest := false
	for _, f := range changed {
		if deleted[f] {
			continue
		}
		if !isTSJSFile(f) || strings.HasSuffix(f, ".d.ts") {
			continue
		}
		if isTSJSTestFile(f) {
			hasTest = true
			continue
		}
		nonTest = append(nonTest, f)
	}
	if len(nonTest) == 0 || t.NonTestable || hasTest || !allowsTSJSTestFile(t.WritableFiles) {
		return nil
	}
	diffLines, addedCodeLines, err := collectAddedDiffLines(wtDir, nonTest, "//")
	if err != nil {
		return nil
	}
	if addedCodeLines >= 5 || matchesAnyRegex(diffLines, addedTSJSFuncRegex) {
		return fmt.Errorf(`behavioral TS/JS changes require new or updated *.test.* / *.spec.* tests (set "non_testable": true if untestable)`)
	}
	return nil
}

func verifyPythonDiffSemantics(wtDir string, t plan.Task, changed []string, deleted map[string]bool) error {
	if !fileExists(filepath.Join(wtDir, "pyproject.toml")) && !fileExists(filepath.Join(wtDir, "setup.py")) && !fileExists(filepath.Join(wtDir, "requirements.txt")) {
		return nil
	}
	var nonTest []string
	hasTest := false
	for _, f := range changed {
		if deleted[f] || !strings.HasSuffix(strings.ToLower(f), ".py") {
			continue
		}
		if isPythonTestFile(f) {
			hasTest = true
			continue
		}
		nonTest = append(nonTest, f)
	}
	if len(nonTest) == 0 || t.NonTestable || hasTest || !allowsPythonTestFile(t.WritableFiles) {
		return nil
	}
	diffLines, addedCodeLines, err := collectAddedDiffLines(wtDir, nonTest, "#")
	if err != nil {
		return nil
	}
	if addedCodeLines >= 5 || matchesAnyRegex(diffLines, addedPyFuncRegex) {
		return fmt.Errorf(`behavioral Python changes require new or updated test_*.py / *_test.py tests (set "non_testable": true if untestable)`)
	}
	return nil
}

func verifyRustDiffSemantics(wtDir string, t plan.Task, changed []string, deleted map[string]bool) error {
	if !fileExists(filepath.Join(wtDir, "Cargo.toml")) {
		return nil
	}
	var rsFiles []string
	hasExternalTest := false
	for _, f := range changed {
		if deleted[f] || !strings.HasSuffix(strings.ToLower(f), ".rs") {
			continue
		}
		norm := filepath.ToSlash(f)
		if strings.HasPrefix(norm, "tests/") || strings.Contains(norm, "/tests/") {
			hasExternalTest = true
			continue
		}
		rsFiles = append(rsFiles, f)
	}
	if len(rsFiles) == 0 || t.NonTestable || hasExternalTest || !allowsTestFile(t.WritableFiles, ".rs") {
		return nil
	}
	diffLines, addedCodeLines, err := collectAddedDiffLines(wtDir, rsFiles, "//")
	if err != nil {
		return nil
	}
	for _, ln := range diffLines {
		if strings.Contains(ln, "#[test]") || strings.Contains(ln, "#[cfg(test)]") {
			return nil
		}
	}
	if addedCodeLines >= 5 || matchesAnyRegex(diffLines, addedRustFuncRegex) {
		return fmt.Errorf(`behavioral Rust changes require #[test] or tests/*.rs coverage (set "non_testable": true if untestable)`)
	}
	return nil
}

func isTSJSFile(f string) bool {
	switch strings.ToLower(filepath.Ext(f)) {
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return true
	default:
		return false
	}
}

func isTSJSTestFile(f string) bool {
	norm := strings.ToLower(filepath.ToSlash(f))
	if strings.Contains(norm, "/__tests__/") || strings.HasPrefix(norm, "__tests__/") {
		return true
	}
	base := filepath.Base(norm)
	return strings.Contains(base, ".test.") || strings.Contains(base, ".spec.")
}

func allowsTSJSTestFile(allowlist []string) bool {
	for _, raw := range allowlist {
		entry := vcs.NormalizeAllowlistEntry(raw)
		if entry == "" {
			continue
		}
		if strings.HasSuffix(entry, "/") || strings.Contains(entry, "*") || isTSJSTestFile(entry) {
			return true
		}
	}
	return false
}

func isPythonTestFile(f string) bool {
	norm := strings.ToLower(filepath.ToSlash(f))
	base := filepath.Base(norm)
	return strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") || strings.HasPrefix(norm, "tests/") || strings.Contains(norm, "/tests/")
}

func allowsPythonTestFile(allowlist []string) bool {
	for _, raw := range allowlist {
		entry := vcs.NormalizeAllowlistEntry(raw)
		if entry == "" {
			continue
		}
		if strings.HasSuffix(entry, "/") || strings.Contains(entry, "*") || isPythonTestFile(entry) {
			return true
		}
	}
	return false
}

func matchesAnyRegex(lines []string, re *regexp.Regexp) bool {
	for _, ln := range lines {
		if re.MatchString(ln) {
			return true
		}
	}
	return false
}

func collectAddedDiffLines(wtDir string, files []string, commentPrefix string) ([]string, int, error) {
	trackedSet := make(map[string]bool, len(files))
	if len(files) > 0 {
		lsArgs := append([]string{"ls-files", "-z", "--"}, files...)
		if out, err := vcs.GitOutput(wtDir, lsArgs...); err == nil {
			for _, entry := range strings.Split(out, "\x00") {
				entry = strings.TrimSpace(entry)
				if entry != "" {
					trackedSet[filepath.ToSlash(entry)] = true
				}
			}
		}
	}
	var tracked, untracked []string
	for _, f := range files {
		if trackedSet[filepath.ToSlash(f)] {
			tracked = append(tracked, f)
		} else {
			untracked = append(untracked, f)
		}
	}
	var lines []string
	addedCode := 0
	if len(tracked) > 0 {
		args := append([]string{"diff", "-U0", "HEAD", "--"}, tracked...)
		if out, err := vcs.GitOutput(wtDir, args...); err == nil {
			for _, ln := range strings.Split(out, "\n") {
				if strings.HasPrefix(ln, "+++") || !strings.HasPrefix(ln, "+") {
					continue
				}
				lines = append(lines, ln)
				trimmed := strings.TrimSpace(strings.TrimPrefix(ln, "+"))
				if trimmed != "" && (commentPrefix == "" || !strings.HasPrefix(trimmed, commentPrefix)) {
					addedCode++
				}
			}
		}
	}
	for _, f := range untracked {
		data, err := os.ReadFile(filepath.Join(wtDir, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		for _, ln := range strings.Split(string(data), "\n") {
			lines = append(lines, "+"+ln)
			trimmed := strings.TrimSpace(ln)
			if trimmed != "" && (commentPrefix == "" || !strings.HasPrefix(trimmed, commentPrefix)) {
				addedCode++
			}
		}
	}
	return lines, addedCode, nil
}

// InferTargetedChecks suggests targeted check commands from changed files and repo manifests.
func InferTargetedChecks(wtDir string, changed []string) []string {
	profiles := DetectProjectLanguages(wtDir, changed)
	var checks []string
	seen := make(map[string]bool)
	add := func(cmd string) {
		if cmd != "" && !seen[cmd] {
			seen[cmd] = true
			checks = append(checks, cmd)
		}
	}

	for _, p := range profiles {
		switch p {
		case ProfileGo:
			pkgs := make(map[string]bool)
			for _, f := range changed {
				if strings.HasSuffix(f, ".go") {
					dir := filepath.ToSlash(filepath.Dir(f))
					if dir == "." {
						pkgs["."] = true
					} else {
						pkgs["./"+dir] = true
					}
				}
			}
			if len(pkgs) > 0 {
				var list []string
				for pkg := range pkgs {
					list = append(list, pkg)
				}
				add("go test " + strings.Join(list, " "))
			} else {
				add("go test ./...")
			}
		case ProfileTSJS:
			if fileExists(filepath.Join(wtDir, "tsconfig.json")) {
				add("npx tsc --noEmit")
			}
			if fileExists(filepath.Join(wtDir, "package.json")) {
				add("npm test")
			}
		case ProfilePython:
			var pyTests []string
			for _, f := range changed {
				if isPythonTestFile(f) {
					pyTests = append(pyTests, f)
				}
			}
			if len(pyTests) > 0 {
				add("pytest " + strings.Join(pyTests, " "))
			} else {
				add("pytest")
			}
		case ProfileRust:
			add("cargo test")
		}
	}
	return checks
}

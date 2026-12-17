package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// CheckSandboxAvailable verifies that the OS sandbox wrapper required for -sandbox is present.
func CheckSandboxAvailable() error {
	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("sandbox-exec"); err != nil {
			return fmt.Errorf("sandbox requested but sandbox-exec not found: %w", err)
		}
		return nil
	case "linux":
		if _, err := exec.LookPath("bwrap"); err != nil {
			return fmt.Errorf("sandbox requested but bwrap not found: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("sandbox mode is not supported on %s", runtime.GOOS)
	}
}

func resolveSandboxWriteDirs(home string, extraDirs []string) []string {
	var out []string
	for _, raw := range extraDirs {
		d := strings.TrimSpace(raw)
		if d == "" {
			continue
		}
		if strings.HasPrefix(d, "~/") {
			if home == "" {
				continue
			}
			d = filepath.Join(home, d[2:])
		} else if !filepath.IsAbs(d) {
			if home == "" {
				continue
			}
			d = filepath.Join(home, d)
		}
		out = append(out, filepath.Clean(d))
	}
	return out
}

// WrapSandboxCmd builds an exec.Cmd optionally wrapped in macOS sandbox-exec or Linux bwrap.
func WrapSandboxCmd(ctx context.Context, wtDir string, sandbox bool, name string, args ...string) (*exec.Cmd, error) {
	return WrapSandboxCmdWithWriteDirs(ctx, wtDir, sandbox, nil, name, args...)
}

// WrapSandboxCmdWithWriteDirs builds an exec.Cmd optionally wrapped in macOS sandbox-exec
// or Linux bwrap, granting write access to the worktree, shared caches, and runner-specific
// SandboxWriteDirs.
func WrapSandboxCmdWithWriteDirs(ctx context.Context, wtDir string, sandbox bool, extraWriteDirs []string, name string, args ...string) (*exec.Cmd, error) {
	if !sandbox {
		return exec.CommandContext(ctx, name, args...), nil
	}
	if err := CheckSandboxAvailable(); err != nil {
		return nil, err
	}
	resolvedWT := wtDir
	if r, err := filepath.EvalSymlinks(wtDir); err == nil {
		resolvedWT = r
	}
	home, homeErr := os.UserHomeDir()
	if homeErr != nil {
		home = ""
	}
	runnerDirs := resolveSandboxWriteDirs(home, extraWriteDirs)
	tmpDir, err := ensureSandboxTmpDir(resolvedWT)
	if err != nil {
		return nil, err
	}

	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("sandbox-exec"); err != nil {
			return nil, fmt.Errorf("sandbox requested but sandbox-exec not found: %w", err)
		}
		profile := buildSBPLProfile(resolvedWT, home, runnerDirs)
		// Wrap with env so TMPDIR survives callers that replace cmd.Env.
		sbArgs := append([]string{"-p", profile, "/usr/bin/env", "TMPDIR=" + tmpDir, "TEMP=" + tmpDir, "TMP=" + tmpDir, name}, args...)
		cmd := exec.CommandContext(ctx, "sandbox-exec", sbArgs...)
		cmd.Env = MergeWorkerEnv(os.Environ(), map[string]string{"TMPDIR": tmpDir, "TEMP": tmpDir, "TMP": tmpDir})
		return cmd, nil
	case "linux":
		if _, err := exec.LookPath("bwrap"); err != nil {
			return nil, fmt.Errorf("sandbox requested but bwrap not found: %w", err)
		}
		bwrapArgs := buildBwrapArgsWithTmp(resolvedWT, home, runnerDirs, tmpDir, name, args)
		cmd := exec.CommandContext(ctx, "bwrap", bwrapArgs...)
		cmd.Env = MergeWorkerEnv(os.Environ(), map[string]string{"TMPDIR": tmpDir, "TEMP": tmpDir, "TMP": tmpDir})
		return cmd, nil
	default:
		return nil, fmt.Errorf("sandbox mode is not supported on %s", runtime.GOOS)
	}
}

func escapeSBPL(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

var sensitiveHomeDotfiles = []string{".ssh", ".aws", ".gnupg", ".netrc", ".kube"}

func buildSBPLProfile(resolvedWT, home string, runnerDirs []string) string {
	var sb strings.Builder
	sb.WriteString("(version 1)\n(allow default)\n(deny file-write*)\n")
	if home != "" {
		for _, name := range sensitiveHomeDotfiles {
			p := filepath.Join(home, name)
			if _, err := os.Lstat(p); err != nil {
				continue
			}
			sb.WriteString(fmt.Sprintf("(deny file-read* (subpath \"%s\"))\n", escapeSBPL(p)))
		}
	}
	writeDirs := []string{
		resolvedWT,
		filepath.Join(resolvedWT, ".tmp"),
		"/tmp",
		"/private/tmp",
		os.TempDir(),
	}
	if home != "" {
		writeDirs = append(writeDirs,
			filepath.Join(home, ".cache"),
			filepath.Join(home, ".npm"),
			filepath.Join(home, "Library", "Caches"),
			filepath.Join(home, "go"),
		)
	}
	writeDirs = append(writeDirs, runnerDirs...)
	if gopath := os.Getenv("GOPATH"); gopath != "" {
		writeDirs = append(writeDirs, gopath)
	}
	if gomod := os.Getenv("GOMODCACHE"); gomod != "" {
		writeDirs = append(writeDirs, gomod)
	}
	if gocache := os.Getenv("GOCACHE"); gocache != "" {
		writeDirs = append(writeDirs, gocache)
	}
	seen := make(map[string]bool, len(writeDirs))
	for _, d := range writeDirs {
		d = filepath.Clean(d)
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		sb.WriteString(fmt.Sprintf("(allow file-write* (subpath \"%s\"))\n", escapeSBPL(d)))
	}
	return sb.String()
}

func ensureSandboxTmpDir(resolvedWT string) (string, error) {
	base := filepath.Join(resolvedWT, ".tmp")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", fmt.Errorf("create sandbox tmp base: %w", err)
	}
	gitignore := filepath.Join(base, ".gitignore")
	if _, err := os.Stat(gitignore); os.IsNotExist(err) {
		if err := os.WriteFile(gitignore, []byte("*\n"), 0o600); err != nil {
			return "", fmt.Errorf("write sandbox tmp .gitignore: %w", err)
		}
	}
	tmpDir, err := os.MkdirTemp(base, "worker-")
	if err != nil {
		return "", fmt.Errorf("create sandbox tmp dir: %w", err)
	}
	return tmpDir, nil
}

func buildBwrapArgs(resolvedWT, home string, runnerDirs []string, name string, args []string) []string {
	tmpDir, err := ensureSandboxTmpDir(resolvedWT)
	if err != nil {
		tmpDir = ""
	}
	return buildBwrapArgsWithTmp(resolvedWT, home, runnerDirs, tmpDir, name, args)
}

func buildBwrapArgsWithTmp(resolvedWT, home string, runnerDirs []string, tmpDir string, name string, args []string) []string {
	bwrapArgs := []string{
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
		"--bind", resolvedWT, resolvedWT,
	}
	var bindDirs []string
	if home != "" {
		for _, sub := range []string{".cache", ".npm", "go"} {
			bindDirs = append(bindDirs, filepath.Join(home, sub))
		}
	}
	// Pre-create missing runner config directories (skipping file paths like .claude.json)
	// so first-run bwrap can bind-mount them instead of leaving them read-only under /.
	for _, p := range runnerDirs {
		p = filepath.Clean(p)
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); os.IsNotExist(err) && !strings.HasSuffix(p, ".json") {
			_ = os.MkdirAll(p, 0o755)
		}
		bindDirs = append(bindDirs, p)
	}
	seen := make(map[string]bool, len(bindDirs))
	for _, p := range bindDirs {
		p = filepath.Clean(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if _, err := os.Stat(p); err == nil {
			bwrapArgs = append(bwrapArgs, "--bind", p, p)
		}
	}
	if home != "" {
		for _, name := range sensitiveHomeDotfiles {
			p := filepath.Join(home, name)
			info, err := os.Stat(p)
			if err != nil {
				continue
			}
			if info.IsDir() {
				bwrapArgs = append(bwrapArgs, "--tmpfs", p)
			} else {
				bwrapArgs = append(bwrapArgs, "--ro-bind", "/dev/null", p)
			}
		}
	}
	if tmpDir != "" {
		bwrapArgs = append(bwrapArgs,
			"--bind", tmpDir, tmpDir,
			"--setenv", "TMPDIR", tmpDir,
			"--setenv", "TEMP", tmpDir,
			"--setenv", "TMP", tmpDir,
		)
	}
	bwrapArgs = append(bwrapArgs, "--die-with-parent", "--", name)
	bwrapArgs = append(bwrapArgs, args...)
	return bwrapArgs
}

// WrapSandboxCommand wraps a worker command in macOS sandbox-exec or Linux bwrap when sandbox is enabled.
func WrapSandboxCommand(sandbox bool, wtDir, bin string, args []string) (string, []string, error) {
	cmd, err := WrapSandboxCmd(context.Background(), wtDir, sandbox, bin, args...)
	if err != nil {
		return "", nil, err
	}
	return cmd.Path, cmd.Args[1:], nil
}

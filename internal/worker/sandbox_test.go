package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEscapeSBPL(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{`plain/path`, `plain/path`},
		{`with\backslash`, `with\\backslash`},
		{`with"quote`, `with\"quote`},
		{`mix\"end\`, `mix\\\"end\\`},
	}
	for _, tc := range tests {
		if got := escapeSBPL(tc.in); got != tc.want {
			t.Fatalf("escapeSBPL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBuildSBPLProfileDeniesPresentSensitiveDotfiles(t *testing.T) {
	home := filepath.Join(t.TempDir(), `home "q" \dir`)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".kube"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".netrc"), []byte("machine example"), 0o600); err != nil {
		t.Fatal(err)
	}

	profile := buildSBPLProfile("/work/tree", home, nil)

	for _, name := range []string{".ssh", ".kube", ".netrc"} {
		p := filepath.Join(home, name)
		want := fmt.Sprintf(`(deny file-read* (subpath "%s"))`, escapeSBPL(p))
		if !strings.Contains(profile, want) {
			t.Fatalf("expected profile to contain %q, got:\n%s", want, profile)
		}
	}
	for _, name := range []string{".aws", ".gnupg"} {
		p := filepath.Join(home, name)
		want := fmt.Sprintf(`(deny file-read* (subpath "%s"))`, escapeSBPL(p))
		if strings.Contains(profile, want) {
			t.Fatalf("expected profile not to deny absent %q, got:\n%s", want, profile)
		}
	}
}

func TestBuildSBPLProfileEscapesBackslashAndQuote(t *testing.T) {
	home := t.TempDir()
	wt := filepath.Join(t.TempDir(), `tree\with"quote`)

	profile := buildSBPLProfile(wt, home, nil)

	escaped := strings.ReplaceAll(wt, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	want := fmt.Sprintf(`(allow file-write* (subpath "%s"))`, escaped)
	if !strings.Contains(profile, want) {
		t.Fatalf("expected profile to contain %q, got:\n%s", want, profile)
	}
	raw := fmt.Sprintf(`(allow file-write* (subpath "%s"))`, wt)
	if strings.Contains(profile, raw) {
		t.Fatalf("expected profile not to contain unescaped path %q, got:\n%s", raw, profile)
	}
}

func TestEnsureSandboxTmpDirIsolatedAndIgnored(t *testing.T) {
	wtDir := t.TempDir()

	first, err := ensureSandboxTmpDir(wtDir)
	if err != nil {
		t.Fatalf("ensureSandboxTmpDir failed: %v", err)
	}
	second, err := ensureSandboxTmpDir(wtDir)
	if err != nil {
		t.Fatalf("ensureSandboxTmpDir second call failed: %v", err)
	}
	if first == second {
		t.Fatalf("expected unique per-worker tmp dirs, both were %q", first)
	}

	base := filepath.Join(wtDir, ".tmp")
	for _, dir := range []string{first, second} {
		if !strings.HasPrefix(dir, base+string(filepath.Separator)) {
			t.Fatalf("expected tmp dir %q under %q", dir, base)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("expected tmp dir %q to exist: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("expected tmp path %q to be a directory", dir)
		}
	}

	gitignore, err := os.ReadFile(filepath.Join(base, ".gitignore"))
	if err != nil {
		t.Fatalf("expected .tmp/.gitignore to exist: %v", err)
	}
	if strings.TrimSpace(string(gitignore)) != "*" {
		t.Fatalf("expected .tmp/.gitignore to ignore all contents, got %q", string(gitignore))
	}
}

func TestBuildBwrapArgsMasksSensitiveDotfilesAndSetsTmpdir(t *testing.T) {
	home := t.TempDir()
	wtDir := t.TempDir()

	for _, dir := range []string{".ssh", ".aws", ".kube"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	netrc := filepath.Join(home, ".netrc")
	if err := os.WriteFile(netrc, []byte("machine example"), 0o600); err != nil {
		t.Fatal(err)
	}

	args := buildBwrapArgs(wtDir, home, nil, "echo", []string{"ok"})
	joined := strings.Join(args, " ")

	for _, dir := range []string{".ssh", ".aws", ".kube"} {
		p := filepath.Join(home, dir)
		want := "--tmpfs " + p
		if !strings.Contains(joined, want) {
			t.Fatalf("expected bwrap args to contain %q, got: %s", want, joined)
		}
	}
	wantNetrc := "--ro-bind /dev/null " + netrc
	if !strings.Contains(joined, wantNetrc) {
		t.Fatalf("expected bwrap args to contain %q, got: %s", wantNetrc, joined)
	}
	if strings.Contains(joined, ".gnupg") {
		t.Fatalf("expected absent .gnupg not to be masked, got: %s", joined)
	}

	tmpDir := flagValue(args, "--setenv", "TMPDIR")
	if tmpDir == "" {
		t.Fatalf("expected --setenv TMPDIR in bwrap args, got: %s", joined)
	}
	if !strings.HasPrefix(tmpDir, filepath.Join(wtDir, ".tmp")+string(filepath.Separator)) {
		t.Fatalf("expected TMPDIR %q inside worktree .tmp dir", tmpDir)
	}
	if _, err := os.Stat(tmpDir); err != nil {
		t.Fatalf("expected TMPDIR %q to exist: %v", tmpDir, err)
	}
	for _, key := range []string{"TEMP", "TMP"} {
		if got := flagValue(args, "--setenv", key); got != tmpDir {
			t.Fatalf("expected %s=%q, got %q", key, tmpDir, got)
		}
	}
}

func TestWrapSandboxCmdProvidesWorktreeTmpdir(t *testing.T) {
	if err := CheckSandboxAvailable(); err != nil {
		t.Skipf("sandbox wrapper not available: %v", err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	wtDir := t.TempDir()
	resolvedWT, err := filepath.EvalSymlinks(wtDir)
	if err != nil {
		resolvedWT = wtDir
	}

	cmd, err := WrapSandboxCmdWithWriteDirs(context.Background(), wtDir, true, nil, "echo", "ok")
	if err != nil {
		t.Fatalf("WrapSandboxCmdWithWriteDirs failed: %v", err)
	}

	var tmpDir string
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, "TMPDIR=") {
			tmpDir = strings.TrimPrefix(entry, "TMPDIR=")
		}
	}
	if tmpDir == "" {
		t.Fatalf("expected TMPDIR in sandbox command env, got: %v", cmd.Env)
	}
	if !strings.HasPrefix(tmpDir, filepath.Join(resolvedWT, ".tmp")+string(filepath.Separator)) {
		t.Fatalf("expected TMPDIR %q inside worktree .tmp dir", tmpDir)
	}
	joined := strings.Join(cmd.Args, " ")
	if !strings.Contains(joined, tmpDir) {
		t.Fatalf("expected sandbox wrapper args to reference TMPDIR %q, got: %s", tmpDir, joined)
	}
}

func flagValue(args []string, flag, key string) string {
	for i := 0; i+2 < len(args); i++ {
		if args[i] == flag && args[i+1] == key {
			return args[i+2]
		}
	}
	return ""
}

package vcs

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
)

// GitOutput runs a git command in dir and returns stdout or a formatted error with stderr.
func GitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s: %w", strings.Join(args, " "), msg, err)
	}
	return stdout.String(), nil
}

// GitRun executes a git command in dir and discards stdout on success.
func GitRun(dir string, args ...string) error {
	_, err := GitOutput(dir, args...)
	return err
}

// CurrentHead returns the abbreviated HEAD commit hash in repoRoot.
func CurrentHead(repoRoot string) string {
	out, err := GitOutput(repoRoot, "rev-parse", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

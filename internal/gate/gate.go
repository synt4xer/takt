package gate

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const defaultHelperCmdTimeout = 15 * time.Second

var (
	goTestCmdRegex      = regexp.MustCompile(`(?:^|[;&|]\s*|\s)go\s+test(?:\s|$)`)
	goTestDummyRunRegex = regexp.MustCompile(`-run(?:=|\s+)['"]?(\^\$|TestNothing|NONE)['"]?(?:\s|$)`)
)

// IsGoTestCommand reports whether cmd invokes `go test`.
func IsGoTestCommand(cmd string) bool {
	return goTestCmdRegex.MatchString(" " + strings.TrimSpace(cmd))
}

// ValidateGoTestTargetedCheck rejects no-op `go test -run ^$` / TestNothing / NONE patterns.
func ValidateGoTestTargetedCheck(cmd string) error {
	if !IsGoTestCommand(cmd) {
		return nil
	}
	if m := goTestDummyRunRegex.FindStringSubmatch(cmd); len(m) > 1 {
		return fmt.Errorf("%q uses dummy no-op -run pattern %q", cmd, m[1])
	}
	return nil
}

// ValidateShellSyntax validates shell command syntax with `sh -n` without executing it.
func ValidateShellSyntax(cmdStr string) error {
	trimmed := strings.TrimSpace(cmdStr)
	if trimmed == "" {
		return fmt.Errorf("empty shell command")
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultHelperCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-n", "-c", trimmed)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("invalid shell syntax in %q: %s (%w)", trimmed, strings.TrimSpace(string(out)), err)
	}
	return nil
}

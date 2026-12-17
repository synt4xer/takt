package scheduler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/synt4xer/takt/internal/worker"
)

func TestBuildRetryHandoffContext_TableDriven(t *testing.T) {
	wt := initSchedulerTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(wt, "README.md"), []byte("init\nmodified line\n"), 0o644); err != nil {
		t.Fatalf("modify README: %v", err)
	}

	cases := []struct {
		name        string
		attempt     int
		errCategory string
		prevErr     string
		wantSubstrs []string
		omitSubstrs []string
	}{
		{
			name:        "basic without error",
			attempt:     2,
			errCategory: "",
			prevErr:     "",
			wantSubstrs: []string{"## Retry Handoff (Attempt 2)", "Current Worktree Diff Stat:", "Current Worktree Patch Tail:", "README.md"},
			omitSubstrs: []string{"Classified Failure Category:", "Previous Failure Summary:"},
		},
		{
			name:        "with category and error",
			attempt:     3,
			errCategory: "compile_error",
			prevErr:     "line1\nline2: undefined foo",
			wantSubstrs: []string{"## Retry Handoff (Attempt 3)", "Classified Failure Category: `compile_error`", "Previous Failure Summary:", "undefined foo"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			if tc.prevErr == "" {
				got = BuildRetryHandoffContext(wt, tc.attempt, tc.errCategory)
			} else {
				got = BuildRetryHandoffContextWithError(wt, tc.attempt, tc.errCategory, tc.prevErr)
			}
			for _, sub := range tc.wantSubstrs {
				if !strings.Contains(got, sub) {
					t.Errorf("expected %q in handoff:\n%s", sub, got)
				}
			}
			for _, sub := range tc.omitSubstrs {
				if strings.Contains(got, sub) {
					t.Errorf("did not expect %q in handoff:\n%s", sub, got)
				}
			}
		})
	}
}

func TestResolveRunnerToolGuidance(t *testing.T) {
	reg := worker.NewRegistryWithSpecs(map[string]worker.RunnerSpec{
		"custom": {
			Binary:       "custom-cli",
			ToolGuidance: "  Use native custom tools.  ",
		},
	})
	cases := []struct {
		name         string
		runner       string
		wantContains string
		wantEmpty    bool
	}{
		{name: "pi built-in", runner: "pi", wantContains: "read, edit, write, grep, find, ls"},
		{name: "opencode default", runner: "opencode", wantEmpty: true},
		{name: "custom spec", runner: "custom", wantContains: "Use native custom tools."},
		{name: "unknown runner", runner: "does-not-exist", wantEmpty: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveRunnerToolGuidance(reg, tc.runner)
			if tc.wantEmpty && got != "" {
				t.Fatalf("expected empty guidance, got %q", got)
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Fatalf("resolveRunnerToolGuidance(%q) = %q, want substring %q", tc.runner, got, tc.wantContains)
			}
		})
	}
}

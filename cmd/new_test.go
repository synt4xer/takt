package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/synt4xer/takt/internal/plan"
)

func TestNewCmdSlugGeneration(t *testing.T) {
	cases := []struct {
		goal string
		want string
	}{
		{"add health endpoint", "add-health-endpoint"},
		{"Add Health Endpoint!", "add-health-endpoint"},
		{"  fix__user--auth  ", "fix-user-auth"},
		{"v2: migrate DB (postgres)", "v2-migrate-db-postgres"},
		{"!!!", "new-plan"},
		{"", "new-plan"},
		{"a very long goal description that should be truncated to keep branch names reasonably short for git",
			"a-very-long-goal-description-that-should-be"},
	}
	for _, tc := range cases {
		if got := slugifyGoal(tc.goal); got != tc.want {
			t.Errorf("slugifyGoal(%q) = %q, want %q", tc.goal, got, tc.want)
		}
		if err := plan.ValidateBranchName("feat/" + slugifyGoal(tc.goal)); err != nil {
			t.Errorf("branch for goal %q invalid: %v", tc.goal, err)
		}
	}
}

func newTestDeps(repoRoot string) newDeps {
	return newDeps{
		getwd: func() (string, error) { return repoRoot, nil },
		headCommit: func(string) (string, error) {
			return "abc123def456", nil
		},
		detectChecks: func(string) (string, []string, []string) {
			return "go", []string{"go vet ./..."}, []string{"go test ./..."}
		},
		savePlan:   plan.SavePlan,
		fileExists: func(p string) bool { _, err := os.Stat(p); return err == nil },
	}
}

func TestNewCmdStarterPlanCreation(t *testing.T) {
	repoRoot := t.TempDir()
	runTestGit(t, repoRoot, "init", "-q")
	runTestGit(t, repoRoot, "config", "user.email", "t@t.t")
	runTestGit(t, repoRoot, "config", "user.name", "T")
	if err := os.WriteFile(filepath.Join(repoRoot, "go.mod"), []byte("module example.com/x\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repoRoot, "add", ".")
	runTestGit(t, repoRoot, "commit", "-q", "-m", "init")

	planPath := filepath.Join(repoRoot, ".agents", "PLAN.json")
	var out strings.Builder
	deps := newTestDeps(repoRoot)
	// Use non-git head? deps returns fixed head; also exercise real getwd-independent path.
	if err := runNewWithDeps(&out, newOptions{planPath: ".agents/PLAN.json"}, "add health endpoint", deps); err != nil {
		t.Fatalf("runNew: %v", err)
	}
	if !strings.Contains(out.String(), "[NEW]") || !strings.Contains(out.String(), "feat/add-health-endpoint") {
		t.Errorf("unexpected output: %q", out.String())
	}
	p, err := plan.LoadPlan(planPath)
	if err != nil {
		t.Fatalf("load plan: %v", err)
	}
	if p.FeatureBranch != "feat/add-health-endpoint" {
		t.Errorf("FeatureBranch = %q", p.FeatureBranch)
	}
	if p.BaseCommit != "abc123def456" {
		t.Errorf("BaseCommit = %q", p.BaseCommit)
	}
	if len(p.FinalChecks) == 0 || len(p.WaveChecks) == 0 {
		t.Errorf("expected detected checks, wave=%v final=%v", p.WaveChecks, p.FinalChecks)
	}
	if len(p.Tasks) != 1 || p.Tasks[0].Status != plan.StatusTodo {
		t.Fatalf("tasks = %+v", p.Tasks)
	}
	if report := plan.LintPlan(p); !report.Valid {
		t.Errorf("lint not valid: %+v", report.Issues)
	}
	if report := plan.LintPlan(p); len(report.Issues) != 0 {
		t.Errorf("expected no lint issues, got %+v", report.Issues)
	}
}

func TestNewCmdRefusesExistingPlanWithoutForce(t *testing.T) {
	repoRoot := t.TempDir()
	planPath := filepath.Join(repoRoot, ".agents", "PLAN.json")
	if err := os.MkdirAll(filepath.Dir(planPath), 0o755); err != nil {
		t.Fatal(err)
	}
	original := []byte("{\"feature_branch\":\"feat/old\"}\n")
	if err := os.WriteFile(planPath, original, 0o644); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	err := runNewWithDeps(&out, newOptions{planPath: ".agents/PLAN.json"}, "add health endpoint", newTestDeps(repoRoot))
	if err == nil {
		t.Fatal("expected error when plan exists without --force")
	}
	if !strings.Contains(err.Error(), "--force") {
		t.Errorf("error should mention --force: %v", err)
	}
	data, _ := os.ReadFile(planPath)
	if string(data) != string(original) {
		t.Errorf("existing plan was modified: %s", data)
	}
}

func TestNewCmdForceOverwrite(t *testing.T) {
	repoRoot := t.TempDir()
	planPath := filepath.Join(repoRoot, ".agents", "PLAN.json")
	if err := os.MkdirAll(filepath.Dir(planPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planPath, []byte("{\"feature_branch\":\"feat/old\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := runNewWithDeps(&out, newOptions{planPath: ".agents/PLAN.json", branch: "feat/custom-branch", force: true}, "add health endpoint", newTestDeps(repoRoot)); err != nil {
		t.Fatalf("runNew --force: %v", err)
	}
	p, err := plan.LoadPlan(planPath)
	if err != nil {
		t.Fatalf("load plan: %v", err)
	}
	if p.FeatureBranch != "feat/custom-branch" {
		t.Errorf("FeatureBranch = %q, want feat/custom-branch", p.FeatureBranch)
	}
	if len(p.Tasks) != 1 {
		t.Errorf("tasks = %+v", p.Tasks)
	}
}

func TestNewCmdRegistered(t *testing.T) {
	root := NewRootCmd(context.Background())
	found := false
	for _, c := range root.Commands() {
		if c.Name() == "new" {
			found = true
			if c.Flags().Lookup("plan") == nil || c.Flags().Lookup("branch") == nil || c.Flags().Lookup("force") == nil {
				t.Errorf("new command missing flags")
			}
		}
	}
	if !found {
		t.Fatal("new command not registered on root")
	}
}

func TestNewCmdEmptyGoalRejected(t *testing.T) {
	repoRoot := t.TempDir()
	var out strings.Builder
	if err := runNewWithDeps(&out, newOptions{planPath: ".agents/PLAN.json"}, "  ", newTestDeps(repoRoot)); err == nil {
		t.Fatal("expected error for empty goal")
	}
}

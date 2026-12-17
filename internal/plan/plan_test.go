package plan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestValidateBranchName(t *testing.T) {
	valid := []string{"feat/user-auth", "fix/cache-race", "refactor/router-cleanup", "docs/api-overview", "test/worker-gate", "chore/lint-config", "feat/PROJ-123", "feat/auth/oauth", "main2feature", "anything-goes", "feat/User_Auth", "feat/auth-plan", "feat/phase-one", "fix/p0-crash", "feat/step-two", "feature/user-auth"}
	for _, b := range valid {
		if err := ValidateBranchName(b); err != nil {
			t.Errorf("ValidateBranchName(%q) unexpected error: %v", b, err)
		}
	}
	invalid := []string{"", "main", "master", "-bad", "feat//x", "feat/x.", "feat/.x", "feat/x.lock", "feat/x y", "feat/x..y", "feat/x@{y", "/feat/x", "feat/x/"}
	for _, b := range invalid {
		if err := ValidateBranchName(b); err == nil {
			t.Errorf("ValidateBranchName(%q) expected error, got nil", b)
		}
	}
	if err := ValidateBranchNameWithPolicy("main", nil, true); err != nil {
		t.Errorf("allowMain main should pass: %v", err)
	}
	pol := &BranchPolicy{BranchPattern: "feat/.+", ForbiddenTerms: []string{"phase"}}
	if err := ValidateBranchNameWithPolicy("fix/foo", pol, false); err == nil {
		t.Error("branch_pattern should reject fix/foo")
	}
	if err := ValidateBranchNameWithPolicy("feat/phase-one", pol, false); err == nil {
		t.Error("forbidden_terms should reject phase")
	}
	if err := ValidateBranchNameWithPolicy("feat/foo", pol, false); err != nil {
		t.Errorf("configured policy valid branch failed: %v", err)
	}
	bad := &BranchPolicy{BranchPattern: "["}
	if err := ValidateBranchNameWithPolicy("feat/foo", bad, false); err == nil {
		t.Error("invalid branch_pattern should error")
	}
}

func TestValidateCommitMessage(t *testing.T) {
	valid := []string{"feat(auth): add jwt token parser", "fix: handle empty payload safely", "refactor(core): extract worker runner", "feat: implement plan parser", "fix: phase 2 cleanup", "chore: p2 polish"}
	for _, m := range valid {
		if err := ValidateCommitMessage(m); err != nil {
			t.Errorf("ValidateCommitMessage(%q) unexpected error: %v", m, err)
		}
	}
	invalid := []string{"", "   "}
	for _, m := range invalid {
		if err := ValidateCommitMessage(m); err == nil {
			t.Errorf("ValidateCommitMessage(%q) expected error, got nil", m)
		}
	}
	pol := &BranchPolicy{CommitPattern: "feat: .*", ForbiddenTerms: []string{"phase"}}
	if err := ValidateCommitMessageWithPolicy("fix: phase one", pol); err == nil {
		t.Error("commit_pattern/forbidden should reject")
	}
	if err := ValidateCommitMessageWithPolicy("feat: add thing", pol); err != nil {
		t.Errorf("valid configured commit rejected: %v", err)
	}
	if err := ValidateCommitMessageWithPolicy("feat: add thing", &BranchPolicy{CommitPattern: "["}); err == nil {
		t.Error("invalid commit_pattern should error")
	}
}

func TestAssertDisjointWritableFiles(t *testing.T) {
	okTasks := []Task{
		{ID: "t1", WritableFiles: []string{"internal/a.go", "internal/a_test.go"}},
		{ID: "t2", WritableFiles: []string{"internal/b.go", "web/app.ts"}},
	}
	if err := AssertDisjointWritableFiles(okTasks); err != nil {
		t.Fatalf("expected disjoint tasks to pass, got: %v", err)
	}

	overlapExact := []Task{
		{ID: "t1", WritableFiles: []string{"internal/a.go"}},
		{ID: "t2", WritableFiles: []string{"./internal/a.go"}},
	}
	if err := AssertDisjointWritableFiles(overlapExact); err == nil {
		t.Fatal("expected overlap error for normalized duplicate file, got nil")
	}

	overlapDir := []Task{
		{ID: "t1", WritableFiles: []string{"web/components/"}},
		{ID: "t2", WritableFiles: []string{"web/components/Button.tsx"}},
	}
	if err := AssertDisjointWritableFiles(overlapDir); err == nil {
		t.Fatal("expected overlap error for overlapping directory/file, got nil")
	}
}

func TestResolveThinking(t *testing.T) {
	cases := []struct {
		base    string
		attempt int
		want    string
	}{
		{"low", 1, "low"},
		{"", 1, "low"},
		{"low", 2, "medium"},
		{"low", 3, "high"},
		{"medium", 1, "medium"},
		{"medium", 2, "medium"},
		{"medium", 3, "high"},
		{"high", 1, "high"},
	}
	for _, tc := range cases {
		if got := ResolveThinking(tc.base, tc.attempt); got != tc.want {
			t.Errorf("ResolveThinking(%q, %d) = %q, want %q", tc.base, tc.attempt, got, tc.want)
		}
	}
}

func TestNeedsNodeModules(t *testing.T) {
	cases := []struct {
		name string
		task Task
		want bool
	}{
		{name: "explicit flag", task: Task{NeedsNodeModules: true}, want: true},
		{name: "writable under web/", task: Task{WritableFiles: []string{"web/src/index.ts"}}, want: true},
		{name: "check uses pnpm", task: Task{TargetedChecks: []string{"pnpm test"}}, want: true},
		{name: "check uses npm", task: Task{TargetedChecks: []string{"npm run build"}}, want: true},
		{name: "check uses playwright", task: Task{TargetedChecks: []string{"npx playwright test"}}, want: true},
		{name: "go only task", task: Task{WritableFiles: []string{"cmd/server/main.go"}, TargetedChecks: []string{"go test ./..."}}, want: false},
	}
	for _, tc := range cases {
		if got := NeedsNodeModules(tc.task); got != tc.want {
			t.Errorf("%s: NeedsNodeModules() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBuildWorkerPromptStaticPrefixStability(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "b.go"), []byte("package b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t1 := Task{
		ID:                 "task-1",
		Title:              "First task",
		WritableFiles:      []string{"a.go"},
		ContextFiles:       []string{"b.go", "a.go"},
		Requirements:       []string{"Do A"},
		AcceptanceCriteria: []string{"A works"},
		TargetedChecks:     []string{"go test ./..."},
	}
	t2 := Task{
		ID:                 "task-2",
		Title:              "Second task",
		WritableFiles:      []string{"b.go"},
		ContextFiles:       []string{"a.go"},
		Requirements:       []string{"Do B"},
		AcceptanceCriteria: []string{"B works"},
		TargetedChecks:     []string{"go vet ./..."},
		LastError:          "previous failure line 1\nprevious failure line 2",
	}

	p1, err := BuildWorkerPrompt(t1, nil, tmp, "")
	if err != nil {
		t.Fatalf("BuildWorkerPrompt(t1) error: %v", err)
	}
	p2, err := BuildWorkerPrompt(t2, nil, tmp, "audit finding")
	if err != nil {
		t.Fatalf("BuildWorkerPrompt(t2) error: %v", err)
	}

	const marker = "## Task Identity"
	i1 := strings.Index(p1, marker)
	i2 := strings.Index(p2, marker)
	if i1 <= 0 || i2 <= 0 {
		t.Fatalf("expected %q marker in both prompts (i1=%d, i2=%d)", marker, i1, i2)
	}
	if p1[:i1] != p2[:i2] {
		t.Fatal("static prompt prefix differs between tasks")
	}

	idxA := strings.Index(p1, "### Context File: a.go")
	idxB := strings.Index(p1, "### Context File: b.go")
	if idxA < 0 || idxB < 0 || idxA > idxB {
		t.Fatalf("expected context files sorted alphabetically (a.go=%d, b.go=%d)", idxA, idxB)
	}

	if !strings.Contains(p2, "## Previous Attempt Error") || !strings.Contains(p2, "## Audit Feedback") {
		t.Fatal("expected error and feedback sections at bottom of p2")
	}
}

func TestPlanSchemaRoundTripAndValidJSON(t *testing.T) {
	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "plan.schema.json"))
	if err != nil {
		t.Fatalf("read plan.schema.json: %v", err)
	}
	if !json.Valid(schemaBytes) {
		t.Fatal("plan.schema.json is not valid JSON")
	}

	const schemaRef = "https://local.agents/schemas/takt-plan.schema.json"
	tmpDir := t.TempDir()
	planPath := filepath.Join(tmpDir, "PLAN.json")
	initial := `{
  "$schema": "` + schemaRef + `",
  "feature_branch": "feat/schema-check",
  "tasks": [
    {
      "id": "t1",
      "wave": 1,
      "title": "Sample task",
      "status": "TODO",
      "attempts": 0,
      "commit_message": "feat: add sample task",
      "writable_files": ["a.go"],
      "requirements": ["Do A"],
      "acceptance_criteria": ["A passes"],
      "targeted_checks": ["go test ./..."]
    }
  ]
}
`
	if err := os.WriteFile(planPath, []byte(initial), 0o644); err != nil {
		t.Fatalf("write temp plan: %v", err)
	}

	p, err := LoadPlan(planPath)
	if err != nil {
		t.Fatalf("LoadPlan: %v", err)
	}
	if p.Schema != schemaRef {
		t.Fatalf("loaded p.Schema = %q, want %q", p.Schema, schemaRef)
	}
	if err := SavePlan(planPath, p); err != nil {
		t.Fatalf("SavePlan: %v", err)
	}

	savedBytes, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatalf("read saved plan: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(savedBytes, &raw); err != nil {
		t.Fatalf("unmarshal saved plan: %v", err)
	}
	if got, _ := raw["$schema"].(string); got != schemaRef {
		t.Fatalf("saved $schema = %q, want %q", got, schemaRef)
	}
}

func TestContextFileLineRangeAndPrompt(t *testing.T) {
	tmp := t.TempDir()
	content := "line1\nline2\nline3\nline4\nline5\n"
	if err := os.WriteFile(filepath.Join(tmp, "sample.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	task := Task{
		ID:                 "T1",
		Wave:               1,
		Title:              "Range test",
		WritableFiles:      []string{"out.go"},
		ContextFiles:       []string{"sample.go:2-4"},
		Requirements:       []string{"Use range"},
		AcceptanceCriteria: []string{"Passes"},
		TargetedChecks:     []string{"go test ./..."},
	}

	prompt, err := BuildWorkerPrompt(task, nil, tmp, "")
	if err != nil {
		t.Fatalf("BuildWorkerPrompt error: %v", err)
	}
	if !strings.Contains(prompt, "### Context File: sample.go (lines 2-4)") {
		t.Fatalf("expected range header in prompt, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, "   2: line2\n   3: line3\n   4: line4") {
		t.Fatalf("expected numbered lines 2-4, got:\n%s", prompt)
	}
	if strings.Contains(prompt, "line1") || strings.Contains(prompt, "line5") {
		t.Fatalf("unexpected lines outside range in prompt:\n%s", prompt)
	}

	if _, _, _, _, err := ParseContextFileSpec("sample.go:5-2"); err == nil {
		t.Fatal("expected error for inverted range 5-2")
	}
}

func TestValidatePlanDAG(t *testing.T) {
	valid := []Task{
		{ID: "T1"},
		{ID: "T2", DependsOn: []string{"T1"}},
		{ID: "T3", DependsOn: []string{"T1", "T2"}},
	}
	if err := ValidateDAG(valid); err != nil {
		t.Fatalf("expected valid DAG, got %v", err)
	}

	unknownDep := []Task{{ID: "T1", DependsOn: []string{"T99"}}}
	if err := ValidateDAG(unknownDep); err == nil {
		t.Fatal("expected error for unknown dependency")
	}

	selfDep := []Task{{ID: "T1", DependsOn: []string{"T1"}}}
	if err := ValidateDAG(selfDep); err == nil {
		t.Fatal("expected error for self dependency")
	}

	cycle := []Task{
		{ID: "T1", DependsOn: []string{"T2"}},
		{ID: "T2", DependsOn: []string{"T1"}},
	}
	if err := ValidateDAG(cycle); err == nil {
		t.Fatal("expected error for dependency cycle")
	}
}

func TestResolveModel(t *testing.T) {
	if got := ResolveModel("plan-m", "esc-m", "", 1); got != "plan-m" {
		t.Fatalf("attempt 1 default = %q, want plan-m", got)
	}
	if got := ResolveModel("plan-m", "esc-m", "task-m", 2); got != "task-m" {
		t.Fatalf("attempt 2 task override = %q, want task-m", got)
	}
	if got := ResolveModel("plan-m", "esc-m", "task-m", 3); got != "esc-m" {
		t.Fatalf("attempt 3 escalation = %q, want esc-m", got)
	}
	if got := ResolveModel("plan-m", "", "task-m", 3); got != "task-m" {
		t.Fatalf("attempt 3 without escalation = %q, want task-m", got)
	}
	if got := ResolveModelForAttempt("base-m", "strong-m", "", 2, true); got != "strong-m" {
		t.Fatalf("expected escalation on repeated attempt 2, got %q", got)
	}
	if got := ResolveModelForAttempt("base-m", "strong-m", "", 2, false); got != "base-m" {
		t.Fatalf("expected base model on non-repeated attempt 2, got %q", got)
	}
}

func TestSharedContextOrderAndNoDuplicateVerification(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "shared.go"), []byte("package shared\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	task := Task{
		ID:                 "T1",
		Wave:               1,
		Title:              "Shared prefix",
		WritableFiles:      []string{"out.go"},
		Requirements:       []string{"Do it"},
		AcceptanceCriteria: []string{"Done"},
		TargetedChecks:     []string{"go test ./..."},
	}

	prompt, err := BuildWorkerPrompt(task, []string{"shared.go"}, tmp, "")
	if err != nil {
		t.Fatalf("BuildWorkerPrompt error: %v", err)
	}
	sharedIdx := strings.Index(prompt, "## Shared Context")
	identityIdx := strings.Index(prompt, "## Task Identity")
	if sharedIdx == -1 || identityIdx == -1 || sharedIdx > identityIdx {
		t.Fatalf("expected ## Shared Context before ## Task Identity; shared=%d identity=%d", sharedIdx, identityIdx)
	}
	if strings.Contains(prompt, "## Targeted Verification") {
		t.Fatalf("expected ## Targeted Verification to be omitted from worker prompt")
	}
}

func TestCheckContextBudgets(t *testing.T) {
	tmp := t.TempDir()
	var bigLines []string
	for i := 0; i < 850; i++ {
		bigLines = append(bigLines, "package main // line")
	}
	if err := os.WriteFile(filepath.Join(tmp, "big.go"), []byte(strings.Join(bigLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write big.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "small.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write small.go: %v", err)
	}

	p := &Plan{
		SharedContext: []string{"small.go"},
		Tasks: []Task{
			{ID: "T1", Status: StatusTodo, ContextFiles: []string{"big.go"}},
			{ID: "T2", Status: StatusTodo, ContextFiles: []string{"big.go:1-50"}},
			{ID: "T3", Status: StatusDone, ContextFiles: []string{"big.go"}},
		},
	}

	warnings := CheckContextBudgets(tmp, p)
	if len(warnings) != 1 {
		t.Fatalf("expected 1 warning (only T1), got %d: %v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], "[BUDGET] T1:") || !strings.Contains(warnings[0], "big.go") {
		t.Fatalf("unexpected warning format: %s", warnings[0])
	}
}

func TestResetInProgressTasks(t *testing.T) {
	tmp := t.TempDir()
	planPath := filepath.Join(tmp, "PLAN.json")
	p := &Plan{
		FeatureBranch: "feat/reset-check",
		Tasks: []Task{
			{ID: "T1", Status: StatusDone},
			{ID: "T2", Status: StatusInProgress},
			{ID: "T3", Status: StatusBlocked},
			{ID: "T4", Status: StatusTodo},
		},
	}
	var mu sync.Mutex
	ResetInProgressTasks(planPath, p, &mu)
	if p.Tasks[0].Status != StatusDone || p.Tasks[1].Status != StatusTodo || p.Tasks[2].Status != StatusBlocked || p.Tasks[3].Status != StatusTodo {
		t.Fatalf("unexpected statuses after reset: %+v", p.Tasks)
	}
	loaded, err := LoadPlan(planPath)
	if err != nil {
		t.Fatalf("LoadPlan after reset: %v", err)
	}
	if loaded.Tasks[1].Status != StatusTodo {
		t.Fatalf("expected saved T2 status TODO, got %s", loaded.Tasks[1].Status)
	}
}

func TestResetInProgressTasksWithSaver(t *testing.T) {
	tmp := t.TempDir()
	planPath := filepath.Join(tmp, "PLAN.json")
	p := &Plan{
		FeatureBranch: "feat/reset-saver",
		Tasks: []Task{
			{ID: "T1", Status: StatusInProgress},
		},
	}
	var mu sync.Mutex
	saver := NewPlanSaver(planPath, 100*time.Millisecond)
	defer func() { _ = saver.Close(nil) }()

	if err := saver.MarkDirty(p); err != nil {
		t.Fatalf("MarkDirty: %v", err)
	}
	ResetInProgressTasksWithSaver(planPath, p, &mu, saver)

	// Wait past the debounce window to ensure no pending write overwrites TODO.
	time.Sleep(150 * time.Millisecond)

	loaded, err := LoadPlan(planPath)
	if err != nil {
		t.Fatalf("LoadPlan: %v", err)
	}
	if loaded.Tasks[0].Status != StatusTodo {
		t.Fatalf("expected T1 status TODO on disk after coordinated reset, got %s", loaded.Tasks[0].Status)
	}
}

func TestResolveTaskTimeout(t *testing.T) {
	d, err := ResolveTaskTimeout("", 6*time.Minute)
	if err != nil || d != 6*time.Minute {
		t.Fatalf("empty timeout: got (%v, %v), want (6m, nil)", d, err)
	}
	d, err = ResolveTaskTimeout("15m", 6*time.Minute)
	if err != nil || d != 15*time.Minute {
		t.Fatalf("15m timeout: got (%v, %v), want (15m, nil)", d, err)
	}
	if _, err := ResolveTaskTimeout("invalid", 6*time.Minute); err == nil {
		t.Fatalf("expected error for invalid timeout")
	}
	if _, err := ResolveTaskTimeout("0s", 6*time.Minute); err == nil {
		t.Fatalf("expected error for non-positive timeout")
	}
}

func TestValidatePlanAllowsAttemptsBeyondMaxAttempts(t *testing.T) {
	for _, attempts := range []int{MaxAttempts + 1, 7} {
		p := &Plan{
			FeatureBranch: "feat/retry-no-reset",
			Tasks: []Task{{
				ID:       "T1",
				Wave:     1,
				Status:   StatusTodo,
				Attempts: attempts,
			}},
		}
		if err := ValidatePlan(p); err != nil {
			t.Fatalf("ValidatePlan(attempts=%d) unexpected error: %v", attempts, err)
		}
	}

	p := &Plan{
		FeatureBranch: "feat/retry-no-reset",
		Tasks:         []Task{{ID: "T1", Wave: 1, Status: StatusTodo, Attempts: -1}},
	}
	if err := ValidatePlan(p); err == nil {
		t.Fatalf("expected ValidatePlan error for negative attempts")
	}
}

func TestValidatePlanSchema(t *testing.T) {
	tmp := t.TempDir()
	validPath := filepath.Join(tmp, "valid.json")
	validJSON := `{
  "$schema": "./plan.schema.json",
  "feature_branch": "feat/schema-check",
  "tasks": [
    {
      "id": "T1",
      "wave": 1,
      "title": "Valid task",
      "status": "TODO",
      "attempts": 0,
      "thinking": "low",
      "timeout": "12m",
      "commit_message": "feat: add valid task",
      "writable_files": ["a.go"],
      "requirements": ["req"],
      "acceptance_criteria": ["ac"],
      "targeted_checks": ["go vet ./..."]
    }
  ]
}`
	if err := os.WriteFile(validPath, []byte(validJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePlanSchema(validPath); err != nil {
		t.Fatalf("expected valid schema to pass, got: %v", err)
	}

	cases := []struct {
		name string
		body string
	}{
		{name: "unknown_field", body: `{"feature_branch":"feat/x","unknown_top":1,"tasks":[{"id":"T1","wave":1,"status":"TODO"}]}`},
		{name: "invalid_thinking", body: `{"feature_branch":"feat/x","tasks":[{"id":"T1","wave":1,"status":"TODO","thinking":"ultra"}]}`},
		{name: "invalid_status", body: `{"feature_branch":"feat/x","tasks":[{"id":"T1","wave":1,"status":"RUNNING","thinking":"low"}]}`},
		{name: "invalid_timeout", body: `{"feature_branch":"feat/x","tasks":[{"id":"T1","wave":1,"status":"TODO","thinking":"low","timeout":"bad"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(tmp, tc.name+".json")
			if err := os.WriteFile(p, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := ValidatePlanSchema(p); err == nil {
				t.Fatalf("expected ValidatePlanSchema error for %s", tc.name)
			}
		})
	}
}

func TestLoadPlanForRepoWithOrchestratorConfig(t *testing.T) {
	repo := t.TempDir()
	agentsDir := filepath.Join(repo, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	repoCfg := `{
  "default_model": "custom/repo-model",
  "escalation_model": "custom/strong-model",
  "worktree_copies": ["web/static"],
  "worktree_setup_cmd": "echo setup",
  "wave_checks": ["npm test"],
  "final_checks": ["npm run build"]
}`
	if err := os.WriteFile(filepath.Join(agentsDir, "orchestrator.json"), []byte(repoCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	planPath := filepath.Join(agentsDir, "PLAN.json")
	planJSON := `{
  "feature_branch": "feat/repo-preset",
  "escalation_model": "override/strong",
  "tasks": [
    {
      "id": "T1",
      "wave": 1,
      "title": "Test task",
      "status": "TODO",
      "attempts": 0,
      "commit_message": "feat: test preset",
      "writable_files": ["src/app.ts"],
      "requirements": ["req"],
      "acceptance_criteria": ["ac"],
      "targeted_checks": ["echo ok"]
    }
  ]
}`
	if err := os.WriteFile(planPath, []byte(planJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	p, err := LoadPlanForRepo(repo, planPath)
	if err != nil {
		t.Fatalf("LoadPlanForRepo failed: %v", err)
	}
	if p.Model != "custom/repo-model" {
		t.Fatalf("Model = %q, want custom/repo-model", p.Model)
	}
	if p.EscalationModel != "override/strong" {
		t.Fatalf("EscalationModel = %q, want override/strong", p.EscalationModel)
	}
	if len(p.WorktreeCopies) != 1 || p.WorktreeCopies[0] != "web/static" {
		t.Fatalf("WorktreeCopies = %v, want [web/static]", p.WorktreeCopies)
	}
	if p.WorktreeSetupCmd != "echo setup" {
		t.Fatalf("WorktreeSetupCmd = %q, want echo setup", p.WorktreeSetupCmd)
	}
	if len(p.FinalChecks) != 1 || p.FinalChecks[0] != "npm run build" {
		t.Fatalf("FinalChecks = %v, want [npm run build]", p.FinalChecks)
	}
}

func TestContextIntelligenceAndSynthesizeWaveDependencies(t *testing.T) {
	tmp := t.TempDir()
	goSrc := "package demo\n\nfunc Helper() int {\n\treturn 1\n}\n\nfunc TargetFunc() int {\n\treturn 42\n}\n"
	tsSrc := "export function unused() {\n  return 0;\n}\n\nexport function renderWidget(name: string) {\n  return `<span>${name}</span>`;\n}\n"
	if err := os.WriteFile(filepath.Join(tmp, "sample.go"), []byte(goSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "app.ts"), []byte(tsSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	task := Task{
		ID:                 "T-CTX",
		Wave:               1,
		Title:              "Context intelligence",
		WritableFiles:      []string{"out.go"},
		ContextFiles:       []string{"sample.go#TargetFunc", "app.ts#renderWidget"},
		Requirements:       []string{"Use TargetFunc"},
		AcceptanceCriteria: []string{"Done"},
	}
	prompt, err := BuildWorkerPrompt(task, []string{"sample.go"}, tmp, "")
	if err != nil {
		t.Fatalf("BuildWorkerPrompt: %v", err)
	}
	if !strings.Contains(prompt, "L1: package demo") {
		t.Fatalf("expected L1: prefix for unsliced context file, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, "### Context File: sample.go#TargetFunc (lines 7-9)") || !strings.Contains(prompt, "return 42") {
		t.Fatalf("expected Go AST symbol slice for TargetFunc, got:\n%s", prompt)
	}
	if strings.Contains(prompt, "### Context File: sample.go#TargetFunc (lines 7-9)\n```\n   3: func Helper") {
		t.Fatalf("unexpected Helper inside TargetFunc slice")
	}
	if !strings.Contains(prompt, "### Context File: app.ts#renderWidget (lines 5-7)") || !strings.Contains(prompt, "renderWidget") {
		t.Fatalf("expected TS symbol slice for renderWidget, got:\n%s", prompt)
	}

	utf8Str := "L1: halo dunia\nL2: こんにちは世界\nL3: akhir\n"
	trunc, wasTrunc := TruncateUTF8Safe(utf8Str, 25)
	if !wasTrunc || !utf8.ValidString(trunc) || strings.Contains(trunc, "こんにちは") {
		t.Fatalf("expected valid UTF-8 newline-safe truncation, got %q (wasTrunc=%v)", trunc, wasTrunc)
	}

	p := &Plan{
		Tasks: []Task{
			{ID: "A", Status: StatusTodo, WritableFiles: []string{"a.go"}, ContextFiles: []string{"shared.md", "a.go", "b.go"}},
			{ID: "B", Status: StatusTodo, WritableFiles: []string{"b.go"}, ContextFiles: []string{"shared.md", "only_b.md"}},
		},
	}
	PromoteSharedContext(p)
	if len(p.SharedContext) != 1 || p.SharedContext[0] != "shared.md" {
		t.Fatalf("expected shared.md promoted to SharedContext, got %v", p.SharedContext)
	}
	if len(p.Tasks[0].ContextFiles) != 2 || len(p.Tasks[1].ContextFiles) != 1 {
		t.Fatalf("expected shared.md deduplicated from task ContextFiles, got A=%v B=%v", p.Tasks[0].ContextFiles, p.Tasks[1].ContextFiles)
	}

	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, "sample.go"), []byte("package demo\n// mutated in worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	retryPrompt, err := BuildWorkerPromptWithBaseline(Task{ID: "R1", Wave: 1, Title: "Retry", WritableFiles: []string{"sample.go"}, ContextFiles: []string{"sample.go"}}, nil, tmp, wt, "", "### Retry Handoff\n")
	if err != nil {
		t.Fatalf("BuildWorkerPromptWithBaseline: %v", err)
	}
	if !strings.Contains(retryPrompt, "TargetFunc") || strings.Contains(retryPrompt, "mutated in worktree") {
		t.Fatalf("expected baseline context from repoRoot, not mutated worktree:\n%s", retryPrompt)
	}

	dagTasks := SynthesizeWaveDependencies([]Task{
		{ID: "w1-a", Wave: 1},
		{ID: "w1-b", Wave: 1},
		{ID: "w2-a", Wave: 2},
	})
	if len(dagTasks[0].DependsOn) != 0 || len(dagTasks[2].DependsOn) != 2 {
		t.Fatalf("expected wave 2 to depend on both wave 1 tasks, got %+v", dagTasks[2].DependsOn)
	}
}

func TestResolveRunnerAndModelForAttemptAndConfigDefaults(t *testing.T) {
	p := &Plan{
		Model:          "fast-model",
		Runner:         "opencode",
		FallbackRunner: "copilot",
		FallbackModel:  "gpt-5-mini",
		EscalationChain: []EscalationTarget{
			{Runner: "copilot", Model: "gpt-5-mini"},
			{Runner: "claude", Model: "sonnet-4"},
		},
	}
	task := Task{ID: "T1"}

	if r, m := ResolveRunnerAndModelForAttempt(p, task, "pi", 1, false); r != "opencode" || m != "fast-model" {
		t.Fatalf("attempt 1 = (%q, %q), want (opencode, fast-model)", r, m)
	}
	if r, m := ResolveRunnerAndModelForAttempt(p, task, "pi", 2, false); r != "copilot" || m != "gpt-5-mini" {
		t.Fatalf("attempt 2 = (%q, %q), want (copilot, gpt-5-mini)", r, m)
	}
	if r, m := ResolveRunnerAndModelForAttempt(p, task, "pi", 3, false); r != "claude" || m != "sonnet-4" {
		t.Fatalf("attempt 3 = (%q, %q), want (claude, sonnet-4)", r, m)
	}

	taskOverride := Task{
		ID:             "T2",
		Runner:         "kiro",
		Model:          "kiro-fast",
		FallbackRunner: "cursor",
	}
	if r, m := ResolveRunnerAndModelForAttempt(p, taskOverride, "pi", 2, false); r != "cursor" || m != "kiro-fast" {
		t.Fatalf("task fallback = (%q, %q), want (cursor, kiro-fast)", r, m)
	}

	rc := &RepoConfig{
		FallbackRunner:  "copilot",
		FallbackModel:   "sonnet-4",
		EscalationChain: []EscalationTarget{{Runner: "copilot", Model: "sonnet-4"}},
	}
	defPlan := &Plan{}
	ApplyRepoConfigDefaults(defPlan, rc)
	if defPlan.FallbackRunner != "copilot" || defPlan.FallbackModel != "sonnet-4" || len(defPlan.EscalationChain) != 1 {
		t.Fatalf("ApplyRepoConfigDefaults did not propagate fallback fields: %+v", defPlan)
	}
}

func TestBuildWorkerPromptWorktreeAndWebSearchRules(t *testing.T) {
	wt := t.TempDir()
	prompt, err := BuildWorkerPrompt(Task{
		ID:            "T11",
		Title:         "Scoped edit",
		Wave:          1,
		WritableFiles: []string{"internal/plan/prompt.go"},
		Requirements:  []string{"Update prompt rules"},
	}, nil, wt, "")
	if err != nil {
		t.Fatalf("BuildWorkerPrompt error: %v", err)
	}
	if strings.Contains(prompt, "apply_edits") || strings.Contains(prompt, "(read, edit, write, grep, find)") {
		t.Fatalf("default static prompt must remain runner-agnostic, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Operate strictly inside the assigned git worktree using relative paths from .") {
		t.Fatalf("prompt missing worktree relative-path rule:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Do NOT perform web searches or web fetches") {
		t.Fatalf("prompt missing web search/fetch prohibition:\n%s", prompt)
	}
}

func TestBuildWorkerPromptPackedWithGuidance(t *testing.T) {
	wt := t.TempDir()
	cases := []struct {
		name         string
		toolGuidance string
		wantSection  bool
	}{
		{
			name:         "empty guidance omits section",
			toolGuidance: "   ",
			wantSection:  false,
		},
		{
			name:         "non-empty guidance placed before Task Identity",
			toolGuidance: "Use my-runner native tools with relative paths.",
			wantSection:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t1 := Task{ID: "T1", Title: "First", Wave: 1, WritableFiles: []string{"a.go"}, Requirements: []string{"Req 1"}}
			t2 := Task{ID: "T2", Title: "Second", Wave: 2, WritableFiles: []string{"b.go"}, Requirements: []string{"Req 2"}}

			p1, err := BuildWorkerPromptPackedWithGuidance(t1, nil, wt, wt, "", "", "", "", tc.toolGuidance)
			if err != nil {
				t.Fatalf("t1 error: %v", err)
			}
			p2, err := BuildWorkerPromptPackedWithGuidance(t2, nil, wt, wt, "", "", "feedback", "retry", tc.toolGuidance)
			if err != nil {
				t.Fatalf("t2 error: %v", err)
			}

			hasSection := strings.Contains(p1, "## Runner Tool Guidance\n")
			if hasSection != tc.wantSection {
				t.Fatalf("hasSection = %v, want %v\n%s", hasSection, tc.wantSection, p1)
			}

			const marker = "## Task Identity"
			i1 := strings.Index(p1, marker)
			i2 := strings.Index(p2, marker)
			if i1 <= 0 || i2 <= 0 {
				t.Fatalf("missing %q marker in prompts", marker)
			}
			if p1[:i1] != p2[:i2] {
				t.Fatalf("static prompt prefix differs between tasks when toolGuidance=%q", tc.toolGuidance)
			}
			if tc.wantSection && !strings.Contains(p1[:i1], strings.TrimSpace(tc.toolGuidance)) {
				t.Fatalf("expected toolGuidance inside static prefix before %q", marker)
			}
		})
	}
}

func TestCheckRequirementsReferencesIgnoresDirectories(t *testing.T) {
	repoRoot := t.TempDir()
	schedDir := filepath.Join(repoRoot, "internal", "scheduler")
	if err := os.MkdirAll(schedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"runner.go", "other.go"} {
		if err := os.WriteFile(filepath.Join(schedDir, name), []byte("package scheduler\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	task := Task{
		ID:            "T13",
		WritableFiles: []string{"internal/scheduler/runner.go"},
		Requirements: []string{
			"Update internal/scheduler package logic",
		},
	}
	if warnings := CheckRequirementsReferences(repoRoot, task, nil); len(warnings) != 0 {
		t.Fatalf("expected no warnings for directory reference, got %v", warnings)
	}

	task.Requirements = append(task.Requirements, "Also inspect internal/scheduler/other.go")
	warnings := CheckRequirementsReferences(repoRoot, task, nil)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "internal/scheduler/other.go") {
		t.Fatalf("expected 1 warning for uncovered file, got %v", warnings)
	}
}

func TestPlanSaverCoalescesAndFlushesTerminalState(t *testing.T) {
	dir := t.TempDir()
	planPath := filepath.Join(dir, "PLAN.json")
	p := &Plan{
		FeatureBranch: "feat/coalesce-save",
		Tasks: []Task{
			{ID: "T1", Title: "Task 1", Wave: 1, Status: StatusTodo},
		},
	}

	saver := NewPlanSaver(planPath, 200*time.Millisecond)
	defer func() { _ = saver.Close(nil) }()

	for i := 1; i <= 10; i++ {
		p.Tasks[0].Attempts = i
		p.Tasks[0].Status = StatusInProgress
		if err := saver.MarkDirty(p); err != nil {
			t.Fatalf("MarkDirty(%d): %v", i, err)
		}
	}

	p.Tasks[0].Status = StatusDone
	p.Tasks[0].CommitHash = "abc1234"
	if err := saver.Flush(p); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	saver.mu.Lock()
	writes := saver.writes
	saver.mu.Unlock()
	if writes == 0 || writes > 2 {
		t.Fatalf("expected coalesced writes between 1 and 2, got %d", writes)
	}

	raw, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var loaded Plan
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if loaded.Tasks[0].Status != StatusDone || loaded.Tasks[0].Attempts != 10 || loaded.Tasks[0].CommitHash != "abc1234" {
		t.Fatalf("unexpected persisted task: %+v", loaded.Tasks[0])
	}

	if err := saver.Close(nil); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := saver.Close(nil); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestOverlapsAnyTask(t *testing.T) {
	others := []Task{
		{ID: "T-1", WritableFiles: []string{"internal/gate/"}},
		{ID: "T-2", WritableFiles: []string{"cmd/main.go"}},
	}
	tests := []struct {
		name      string
		candidate Task
		want      bool
	}{
		{name: "disjoint file", candidate: Task{ID: "T-3", WritableFiles: []string{"README.md"}}, want: false},
		{name: "overlaps directory", candidate: Task{ID: "T-3", WritableFiles: []string{"internal/gate/gate.go"}}, want: true},
		{name: "overlaps exact file", candidate: Task{ID: "T-3", WritableFiles: []string{"cmd/main.go"}}, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := OverlapsAnyTask(tc.candidate, others); got != tc.want {
				t.Fatalf("OverlapsAnyTask() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAssertDAGSiblingDisjointWritableFiles(t *testing.T) {
	tests := []struct {
		name    string
		tasks   []Task
		wantErr bool
	}{
		{
			name: "disjoint siblings",
			tasks: []Task{
				{ID: "T-1", Status: StatusTodo, WritableFiles: []string{"a.go"}},
				{ID: "T-2", Status: StatusTodo, WritableFiles: []string{"b.go"}},
			},
			wantErr: false,
		},
		{
			name: "ancestor descendant allowed to overlap",
			tasks: []Task{
				{ID: "T-1", Status: StatusTodo, WritableFiles: []string{"a.go"}},
				{ID: "T-2", Status: StatusTodo, DependsOn: []string{"T-1"}, WritableFiles: []string{"a.go"}},
			},
			wantErr: false,
		},
		{
			name: "done task ignored for overlap",
			tasks: []Task{
				{ID: "T-1", Status: StatusDone, WritableFiles: []string{"a.go"}},
				{ID: "T-2", Status: StatusTodo, WritableFiles: []string{"a.go"}},
			},
			wantErr: false,
		},
		{
			name: "parallel siblings overlapping rejected",
			tasks: []Task{
				{ID: "T-1", Status: StatusTodo, WritableFiles: []string{"pkg/"}},
				{ID: "T-2", Status: StatusTodo, WritableFiles: []string{"pkg/file.go"}},
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := AssertDAGSiblingDisjointWritableFiles(tc.tasks)
			if (err != nil) != tc.wantErr {
				t.Fatalf("AssertDAGSiblingDisjointWritableFiles() err=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestSelectWavesAndCompletionHelpers(t *testing.T) {
	tasks := []Task{
		{ID: "T-1", Wave: 2, Status: StatusTodo},
		{ID: "T-2", Wave: 1, Status: StatusDone},
		{ID: "T-3", Wave: 1, Status: StatusTodo},
	}

	wp, err := SelectWaves(tasks, "")
	if err != nil {
		t.Fatalf("SelectWaves all: %v", err)
	}
	if len(wp.Order) != 2 || wp.Order[0] != 1 || wp.Order[1] != 2 {
		t.Fatalf("unexpected wave order: %v", wp.Order)
	}
	if len(wp.ByWave[1]) != 1 || wp.ByWave[1][0] != 2 {
		t.Fatalf("expected only pending task index 2 in wave 1, got %v", wp.ByWave[1])
	}

	single, err := SelectWaves(tasks, "T-2")
	if err != nil || len(single.Order) != 1 || single.Order[0] != 1 {
		t.Fatalf("SelectWaves target T-2: wp=%+v err=%v", single, err)
	}

	if _, err := SelectWaves(tasks, "MISSING"); err == nil {
		t.Fatal("expected error for missing targetID")
	}

	if AllTasksDone(nil) {
		t.Fatal("AllTasksDone(nil) should be false")
	}
	if AllTasksDone(tasks) {
		t.Fatal("AllTasksDone(pending) should be false")
	}
	if !AllTasksDone([]Task{{ID: "T-1", Status: StatusDone}}) {
		t.Fatal("AllTasksDone(all done) should be true")
	}
	if IsWaveComplete(tasks, 1) {
		t.Fatal("IsWaveComplete(wave 1) should be false")
	}
	if !IsWaveComplete([]Task{{ID: "T-1", Wave: 1, Status: StatusDone}}, 1) {
		t.Fatal("IsWaveComplete(wave 1 all done) should be true")
	}
}

func TestResolveTaskRunnerOverridePrecedence(t *testing.T) {
	tests := []struct {
		name          string
		plan          *Plan
		task          Task
		defaultRunner string
		want          string
	}{
		{
			name:          "plan override beats task and plan runners",
			plan:          &Plan{Runner: "plan-runner", RunnerOverride: "cli-runner"},
			task:          Task{Runner: "task-runner"},
			defaultRunner: "pi",
			want:          "cli-runner",
		},
		{
			name:          "task runner wins without override",
			plan:          &Plan{Runner: "plan-runner"},
			task:          Task{Runner: "task-runner"},
			defaultRunner: "pi",
			want:          "task-runner",
		},
		{
			name:          "plan runner wins without task runner or override",
			plan:          &Plan{Runner: "plan-runner"},
			task:          Task{},
			defaultRunner: "pi",
			want:          "plan-runner",
		},
		{
			name:          "default runner used when plan has no runner",
			plan:          &Plan{},
			task:          Task{},
			defaultRunner: "opencode",
			want:          "opencode",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveTaskRunner(tc.task, tc.plan, tc.defaultRunner); got != tc.want {
				t.Fatalf("ResolveTaskRunner() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveAuditorRunner(t *testing.T) {
	tests := []struct {
		name          string
		plan          *Plan
		defaultRunner string
		want          string
	}{
		{name: "nil plan uses defaultRunner", plan: nil, defaultRunner: "opencode", want: "opencode"},
		{name: "nil plan empty default falls back to pi", plan: nil, defaultRunner: "", want: "pi"},
		{name: "plan runner fallback", plan: &Plan{Runner: "codex"}, defaultRunner: "opencode", want: "codex"},
		{name: "plan auditor_runner wins", plan: &Plan{Runner: "codex", AuditorRunner: "claude"}, defaultRunner: "opencode", want: "claude"},
		{name: "plan override beats plan runner", plan: &Plan{Runner: "codex", RunnerOverride: "cli-runner"}, defaultRunner: "opencode", want: "cli-runner"},
		{name: "plan auditor_runner preserves explicit auditor config", plan: &Plan{Runner: "codex", AuditorRunner: "claude", RunnerOverride: "cli-runner"}, defaultRunner: "opencode", want: "claude"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveAuditorRunner(tc.plan, tc.defaultRunner); got != tc.want {
				t.Fatalf("ResolveAuditorRunner() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPlanSchemaAndValidationAlignment(t *testing.T) {
	if DefaultModel != "" {
		t.Fatalf("DefaultModel = %q, want empty string", DefaultModel)
	}

	tmp := t.TempDir()
	validBody := `{
  "feature_branch": "feat/schema-sync",
  "tasks": [
    {
      "id": "T1",
      "wave": 1,
      "title": "Validate snake_case usage and omitted attempts",
      "status": "GATE_PASSED",
      "commit_message": "feat: support gate passed status",
      "writable_files": ["internal/plan/validation.go"],
      "requirements": ["req"],
      "acceptance_criteria": ["ac"],
      "targeted_checks": ["go test ./internal/plan/..."],
      "usage": {"input": 100, "output": 50, "cache_read": 25, "cache_write": 10}
    },
    {
      "id": "T2",
      "wave": 2,
      "title": "Validate integrate failed status",
      "status": "INTEGRATE_FAILED",
      "commit_message": "fix: handle integrate failed status",
      "writable_files": ["plan.schema.json"],
      "requirements": ["req"],
      "acceptance_criteria": ["ac"],
      "targeted_checks": ["go test ./internal/plan/..."]
    }
  ]
}`
	validPath := filepath.Join(tmp, "valid-aligned.json")
	if err := os.WriteFile(validPath, []byte(validBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePlanSchema(validPath); err != nil {
		t.Fatalf("ValidatePlanSchema(valid) unexpected error: %v", err)
	}
	p, err := LoadPlan(validPath)
	if err != nil {
		t.Fatalf("LoadPlan(valid) unexpected error: %v", err)
	}
	if err := ValidatePlan(p); err != nil {
		t.Fatalf("ValidatePlan(valid) unexpected error: %v", err)
	}
	if p.Tasks[0].Usage == nil || p.Tasks[0].Usage.Input != 100 || p.Tasks[0].Usage.Output != 50 || p.Tasks[0].Usage.CacheRead != 25 || p.Tasks[0].Usage.CacheWrite != 10 {
		t.Fatalf("unexpected parsed usage: %+v", p.Tasks[0].Usage)
	}

	if err := ValidateCommitMessage("feat: add phase one"); err != nil {
		t.Fatalf("decoupled ValidateCommitMessage should allow phase without policy: %v", err)
	}
	if err := ValidateCommitMessageWithPolicy("feat: add phase one", &BranchPolicy{ForbiddenTerms: []string{"phase"}}); err == nil {
		t.Fatal("expected policy forbidden term to reject")
	}

	schemaData, err := os.ReadFile(filepath.Join("..", "..", "plan.schema.json"))
	if err != nil {
		t.Fatalf("read plan.schema.json: %v", err)
	}
	var schema struct {
		Title      string `json:"title"`
		Properties struct {
			Model struct {
				Default string `json:"default"`
			} `json:"model"`
		} `json:"properties"`
		Defs struct {
			Task struct {
				Required   []string `json:"required"`
				Properties struct {
					CommitMessage struct {
						Not *struct {
							Pattern string `json:"pattern"`
						} `json:"not,omitempty"`
					} `json:"commit_message"`
					Usage struct {
						Properties map[string]any `json:"properties"`
					} `json:"usage"`
				} `json:"properties"`
			} `json:"task"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(schemaData, &schema); err != nil {
		t.Fatalf("unmarshal plan.schema.json: %v", err)
	}
	if schema.Title != "Takt Execution Plan" {
		t.Fatalf("schema.Title = %q, want Takt Execution Plan", schema.Title)
	}
	if schema.Properties.Model.Default != DefaultModel {
		t.Fatalf("schema model.default = %q, want %q", schema.Properties.Model.Default, DefaultModel)
	}
	for _, req := range schema.Defs.Task.Required {
		if req == "attempts" {
			t.Fatal("schema task.required should not include 'attempts'")
		}
	}
	// commit_message pattern is policy-driven; schema no longer hardcodes forbidden terms
	for _, key := range []string{"input", "output", "cache_read", "cache_write"} {
		if _, ok := schema.Defs.Task.Properties.Usage.Properties[key]; !ok {
			t.Fatalf("schema task.usage.properties missing %q", key)
		}
	}
}

func TestBuildWorkerPromptRetryErrorAppearsOnce(t *testing.T) {
	dir := t.TempDir()
	lastErr := "compile failed: unique_retry_err_token"
	task := Task{
		ID:            "T1",
		Title:         "Retry prompt dedup",
		Wave:          1,
		WritableFiles: []string{"a.go"},
		Requirements:  []string{"Fix compile error"},
		LastError:     lastErr,
	}
	retryCtx := "## Retry Handoff (Attempt 2)\n- Classified Failure Category: `compile_error`\n- Previous Failure Summary:\n```\n" + lastErr + "\n```\n"

	prompt, err := BuildWorkerPromptPackedWithGuidance(task, nil, dir, dir, "", "", "", retryCtx, "")
	if err != nil {
		t.Fatalf("BuildWorkerPromptPackedWithGuidance: %v", err)
	}
	if strings.Contains(prompt, "## Previous Attempt Error") {
		t.Fatalf("retry prompt must not duplicate Previous Attempt Error:\n%s", prompt)
	}
	if got := strings.Count(prompt, "Previous Failure Summary:"); got != 1 {
		t.Fatalf("Previous Failure Summary count = %d, want 1:\n%s", got, prompt)
	}
	if got := strings.Count(prompt, "unique_retry_err_token"); got != 1 {
		t.Fatalf("error text count = %d, want 1:\n%s", got, prompt)
	}
}

func TestBuildWorkerPromptSnapshotStableAcrossBaselineChanges(t *testing.T) {
	baseline := t.TempDir()
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(baseline, "shared.go"), []byte("package baseline\n// BASELINE_SHARED_MARKER\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseline, "ctx.go"), []byte("package baseline\n// BASELINE_CTX_MARKER\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shared := []string{"shared.go"}
	task := Task{
		ID:            "T-SNAP",
		Title:         "Snapshot stability",
		Wave:          1,
		WritableFiles: []string{"out.go"},
		ContextFiles:  []string{"ctx.go"},
		Requirements:  []string{"Keep baseline stable"},
	}
	snapshot := CaptureContextFileSnapshot(baseline, shared, task.ContextFiles)

	p1, err := BuildWorkerPromptPackedWithGuidanceSnapshot(task, shared, snapshot, baseline, worktree, "", "", "", "", "")
	if err != nil {
		t.Fatalf("build first prompt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(baseline, "shared.go"), []byte("package baseline\n// MUTATED_BASELINE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseline, "ctx.go"), []byte("package baseline\n// MUTATED_BASELINE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "ctx.go"), []byte("package worktree\n// MUTATED_WORKTREE\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p2, err := BuildWorkerPromptPackedWithGuidanceSnapshot(task, shared, snapshot, baseline, worktree, "", "", "", "## Retry Handoff (Attempt 2)\n", "")
	if err != nil {
		t.Fatalf("build retry prompt: %v", err)
	}
	const marker = "\n## Requirements\n"
	i1 := strings.Index(p1, marker)
	i2 := strings.Index(p2, marker)
	if i1 <= 0 || i2 <= 0 {
		t.Fatalf("missing %q marker in prompts", marker)
	}
	if p1[:i1] != p2[:i2] {
		t.Fatalf("baseline context prefix changed across attempts:\nattempt1:\n%s\nattempt2:\n%s", p1[:i1], p2[:i2])
	}
	for _, p := range []string{p1, p2} {
		if !strings.Contains(p, "BASELINE_SHARED_MARKER") || !strings.Contains(p, "BASELINE_CTX_MARKER") {
			t.Fatalf("prompt lost baseline context markers:\n%s", p)
		}
		if strings.Contains(p, "MUTATED_BASELINE") || strings.Contains(p, "MUTATED_WORKTREE") {
			t.Fatalf("prompt leaked mutated context:\n%s", p)
		}
	}
}

func TestApplyPlanDefaultsWaveStatusInference(t *testing.T) {
	p := &Plan{FeatureBranch: "feat/x", Tasks: []Task{
		{ID: "T1", Title: "First task", WritableFiles: []string{"a.txt"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"ac"}},
		{ID: "T2", Title: "Second task", DependsOn: []string{"T1"}, WritableFiles: []string{"b.go"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"ac"}, TargetedChecks: []string{"go test ./..."}},
		{ID: "T3", Title: "Third task", DependsOn: []string{"T2"}, WritableFiles: []string{"c.md"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"ac"}},
		{ID: "T4", Title: "Explicit task", Wave: 5, Status: StatusInProgress, WritableFiles: []string{"d.go"}, Requirements: []string{"r"}, AcceptanceCriteria: []string{"ac"}, TargetedChecks: []string{"go test ./..."}},
	}}
	ApplyPlanDefaults(p)
	if p.Tasks[0].Wave != 1 || p.Tasks[0].Status != StatusTodo || p.Tasks[0].CommitMessage != "chore: First task" {
		t.Fatalf("T1 inferred wrong: %+v", p.Tasks[0])
	}
	if p.Tasks[1].Wave != 2 || p.Tasks[2].Wave != 3 {
		t.Fatalf("topological waves wrong: %+v", p.Tasks)
	}
	if p.Tasks[3].Wave != 5 || p.Tasks[3].Status != StatusInProgress {
		t.Fatalf("explicit preserved wrong: %+v", p.Tasks[3])
	}
	if DeriveCommitMessage(Task{Title: "Add thing."}) != "chore: Add thing" {
		t.Fatal("derive should trim trailing period")
	}
	if err := ValidatePlan(p); err != nil {
		t.Fatalf("ValidatePlan after defaults (non-code omission allowed): %v", err)
	}
}
func TestNonCodeTargetedChecksOmissionAndCodeRequires(t *testing.T) {
	mk := func(files []string) *Plan {
		return &Plan{FeatureBranch: "feat/x", Tasks: []Task{{ID: "T1", Wave: 1, Title: "Docs task", Status: StatusTodo, WritableFiles: files, Requirements: []string{"r"}, AcceptanceCriteria: []string{"ac"}}}}
	}
	for _, f := range []string{"README.md", "a.txt", "a.json", "a.yaml", "a.yml", "a.toml"} {
		if err := ValidatePlan(mk([]string{f})); err != nil {
			t.Errorf("non-code %s should allow omission: %v", f, err)
		}
		if !IsNonCodeWritableFile(f) || !AllWritableFilesNonCode([]string{f}) {
			t.Errorf("IsNonCode %s failed", f)
		}
	}
	if err := ValidatePlan(mk([]string{"a.go"})); err == nil {
		t.Error("code task without targeted_checks should fail")
	}
	if err := ValidatePlan(mk([]string{"a.md", "a.go"})); err == nil {
		t.Error("mixed task without checks should fail")
	}
	if AllWritableFilesNonCode(nil) {
		t.Error("empty should be false")
	}
}
func TestLoadPlanOmittingStatusWaveCommitChecks(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "PLAN.json")
	body := `{"feature_branch":"feat/auth/oauth","tasks":[{"id":"T1","title":"Docs only task","writable_files":["README.md"],"requirements":["r"],"acceptance_criteria":["ac"]},{"id":"T2","title":"Next docs","depends_on":["T1"],"writable_files":["docs/guide.md"],"requirements":["r"],"acceptance_criteria":["ac"]}]}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPlan(path)
	if err != nil {
		t.Fatalf("LoadPlan omitted fields: %v", err)
	}
	if p.Tasks[0].Status != StatusTodo || p.Tasks[0].Wave != 1 || p.Tasks[0].CommitMessage != "chore: Docs only task" {
		t.Fatalf("T1 defaults: %+v", p.Tasks[0])
	}
	if p.Tasks[1].Wave != 2 {
		t.Fatalf("T2 wave=%d want 2", p.Tasks[1].Wave)
	}
	if len(p.ExcludeRules) != 0 || len(DefaultExcludeRules) != 0 {
		t.Fatal("default exclude rules should be nil/empty")
	}
	if err := ValidatePlanSchema(path); err != nil {
		t.Fatalf("ValidatePlanSchema omitted fields: %v", err)
	}
}
func TestOrchestratorPolicyOverridesBranchCommitAndRules(t *testing.T) {
	repo := t.TempDir()
	agents := filepath.Join(repo, ".agents")
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"policy":{"branch_pattern":"feat/.+","forbidden_terms":["phase"],"commit_pattern":"feat: .*"},"exclude_rules":["local.md"],"force_inline_rules":["inline.md"],"context_pack":{"budget_bytes":4096,"enabled":true}}`
	if err := os.WriteFile(filepath.Join(agents, "orchestrator.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, err := LoadOrchestratorConfig(repo)
	if err != nil || rc.Policy == nil || rc.Policy.BranchPattern != "feat/.+" || rc.ContextPack == nil || rc.ContextPack.BudgetBytes != 4096 {
		t.Fatalf("orchestrator load: %+v %v", rc, err)
	}
	if err := ValidateBranchNameWithPolicy("fix/foo", rc.Policy, false); err == nil {
		t.Error("strict branch_pattern should reject fix/foo")
	}
	if err := ValidateBranchNameWithPolicy("feat/phase-one", rc.Policy, false); err == nil {
		t.Error("forbidden term should reject")
	}
	planPath := filepath.Join(agents, "PLAN.json")
	body := `{"feature_branch":"fix/foo","tasks":[{"id":"T1","wave":1,"title":"Task one","status":"TODO","commit_message":"fix: something","writable_files":["a.go"],"requirements":["r"],"acceptance_criteria":["ac"],"targeted_checks":["go test ./..."]}]}`
	if err := os.WriteFile(planPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPlanForRepo(repo, planPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(p.ExcludeRules) != 1 || p.ExcludeRules[0] != "local.md" || len(p.ForceInlineRules) != 1 || p.ContextPack == nil || p.ContextPack.BudgetBytes != 4096 {
		t.Fatalf("policy applied wrong: %+v cp=%+v", p, p.ContextPack)
	}
	if err := ValidatePlan(p); err == nil {
		t.Error("ValidatePlan should enforce orchestrator policy patterns")
	}
	// valid under policy passes
	p.FeatureBranch = "feat/foo"
	p.Tasks[0].CommitMessage = "feat: something"
	if err := ValidatePlan(p); err != nil {
		t.Fatalf("valid under policy: %v", err)
	}
	// allow_main via top-level
	cfg2 := `{"allow_main":true}`
	if err := os.WriteFile(filepath.Join(agents, "orchestrator.json"), []byte(cfg2), 0o644); err != nil {
		t.Fatal(err)
	}
	rc2, _ := LoadOrchestratorConfig(repo)
	pp := &Plan{}
	ApplyRepoConfigDefaults(pp, rc2)
	if err := ValidateBranchNameWithPolicy("main", pp.Policy, pp.Policy != nil && pp.Policy.AllowMain); err != nil {
		t.Fatalf("allow_main should pass: %v", err)
	}
}

func TestLoadPlanJSONCCommentsAndTrailingCommas(t *testing.T) {
	want := "https://example.com/a // kept /* intact */"
	body := `{
		// line comment
		"feature_branch": "feat/jsonc",
		"base_commit": "abc123",
		"model": "m1",
		/* block comment */
		"final_checks": ["go test ./...",],
		"tasks": [
			{
				"id": "T1",
				"title": "Use url",
				"requirements": ["` + want + `",], // trailing comma in list
				"writable_files": ["a.go"],
				"acceptance_criteria": ["ac"],
				"context_files": [],
				"targeted_checks": ["go vet ./..."],
			},
		],
	}`
	tmp := t.TempDir()
	for _, name := range []string{"PLAN.jsonc", "PLAN.json"} {
		path := filepath.Join(tmp, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		p, err := LoadPlanForRepo("", path)
		if err != nil {
			t.Fatalf("%s: load: %v", name, err)
		}
		if p.FeatureBranch != "feat/jsonc" || len(p.Tasks) != 1 {
			t.Fatalf("%s: unexpected plan %+v", name, p)
		}
		if len(p.Tasks[0].Requirements) != 1 || p.Tasks[0].Requirements[0] != want {
			t.Errorf("%s: string literal mangled: %q", name, p.Tasks[0].Requirements)
		}
		if p.Tasks[0].Status != StatusTodo {
			t.Errorf("%s: status default = %q, want %q", name, p.Tasks[0].Status, StatusTodo)
		}
	}
}

func TestNormalizeJSONCEscapedQuotes(t *testing.T) {
	body := `{"model":"a\" // not a comment","final_checks":[],"tasks":[]}`
	out, err := normalizeJSONC([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	p, err := LoadPlanForRepo("", writeTempPlan(t, body, "PLAN.jsonc"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if p.Model != `a" // not a comment` {
		t.Errorf("model = %q", p.Model)
	}
	if !strings.Contains(string(out), `// not a comment`) {
		t.Errorf("normalized lost comment markers inside string: %s", out)
	}
}

func writeTempPlan(t *testing.T, body, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

var planYAMLSample = `feature_branch: feat/yaml-plan
base_commit: def456
model: m-yaml
final_checks:
  - go test ./...
tasks:
  - id: T1
    title: First task
    writable_files:
      - a.go
    requirements:
      - "keep # hash and // slashes"
    acceptance_criteria: [works]
    targeted_checks:
      - go vet ./...
  - id: T2
    title: Second task
    depends_on:
      - T1
    writable_files: [b.go]
    requirements: [req2]
    acceptance_criteria: [ac2]
    targeted_checks: [go test ./...]
`

func TestLoadPlanYAMLTasksAndWaveInference(t *testing.T) {
	for _, name := range []string{"PLAN.yaml", "PLAN.yml"} {
		path := writeTempPlan(t, planYAMLSample, name)
		p, err := LoadPlanForRepo("", path)
		if err != nil {
			t.Fatalf("%s: load: %v", name, err)
		}
		if p.FeatureBranch != "feat/yaml-plan" || p.Model != "m-yaml" || len(p.FinalChecks) != 1 {
			t.Fatalf("%s: unexpected plan %+v", name, p)
		}
		if len(p.Tasks) != 2 {
			t.Fatalf("%s: tasks = %d, want 2", name, len(p.Tasks))
		}
		t1, t2 := p.Tasks[0], p.Tasks[1]
		if t1.ID != "T1" || t1.Wave != 1 || t1.Status != StatusTodo {
			t.Errorf("%s: T1 = %+v", name, t1)
		}
		if len(t1.WritableFiles) != 1 || t1.WritableFiles[0] != "a.go" {
			t.Errorf("%s: T1 writable_files = %v", name, t1.WritableFiles)
		}
		if len(t1.Requirements) != 1 || t1.Requirements[0] != "keep # hash and // slashes" {
			t.Errorf("%s: T1 requirements = %v", name, t1.Requirements)
		}
		if t1.CommitMessage != "chore: First task" {
			t.Errorf("%s: T1 commit_message = %q", name, t1.CommitMessage)
		}
		if t2.Wave != 2 || len(t2.DependsOn) != 1 || len(t2.WritableFiles) != 1 || t2.WritableFiles[0] != "b.go" {
			t.Errorf("%s: T2 = %+v", name, t2)
		}
		if err := ValidateDAG(p.Tasks); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestParsePlanYAMLRejectsInvalid(t *testing.T) {
	if _, err := parsePlanYAML([]byte("- just\n- a list\n")); err == nil {
		t.Error("top-level list should error")
	}
	if _, err := parsePlanYAML([]byte("")); err == nil {
		t.Error("empty plan should error")
	}
}

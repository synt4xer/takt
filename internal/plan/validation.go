package plan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/synt4xer/takt/internal/vcs"
)

const (
	DefaultModel = ""
	MaxAttempts  = 3
)

var (
	DefaultExcludeRules     = []string(nil)
	DefaultForceInlineRules = []string(nil)
)

// ValidatePlanSchema strictly validates a PLAN.json file against expected fields and ranges.
func ValidatePlanSchema(planPath string) error {
	data, err := os.ReadFile(planPath)
	if err != nil {
		return fmt.Errorf("read %q: %w", planPath, err)
	}
	var strict Plan
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&strict); err != nil {
		return fmt.Errorf("json schema mismatch: %w", err)
	}
	ApplyPlanDefaults(&strict)
	return ValidatePlan(&strict)
}

// ValidatePlan validates an in-memory Plan against required fields and value ranges.
func ValidatePlan(strict *Plan) error {
	if strict == nil {
		return errors.New("plan is nil")
	}
	if strings.TrimSpace(strict.FeatureBranch) == "" {
		return errors.New("missing required field: feature_branch")
	}
	allowMain := strict.Policy != nil && strict.Policy.AllowMain
	if err := ValidateBranchNameWithPolicy(strict.FeatureBranch, strict.Policy, allowMain); err != nil {
		return fmt.Errorf("feature_branch: %w", err)
	}
	if strict.Policy != nil {
		if strings.TrimSpace(strict.Policy.BranchPattern) != "" {
			if _, err := compilePolicyPattern(strict.Policy.BranchPattern); err != nil {
				return fmt.Errorf("policy.branch_pattern: %w", err)
			}
		}
		if strings.TrimSpace(strict.Policy.CommitPattern) != "" {
			if _, err := regexp.Compile(strict.Policy.CommitPattern); err != nil {
				return fmt.Errorf("policy.commit_pattern: %w", err)
			}
		}
	}
	if len(strict.Tasks) == 0 {
		return errors.New("tasks must contain at least 1 task")
	}
	for i, t := range strict.Tasks {
		label := t.ID
		if strings.TrimSpace(label) == "" {
			label = fmt.Sprintf("tasks[%d]", i)
		}
		if t.Wave < 0 {
			return fmt.Errorf("%s: wave must be >= 1", label)
		}
		if t.Attempts < 0 {
			return fmt.Errorf("%s: attempts %d must be >= 0", label, t.Attempts)
		}
		switch t.Status {
		case "", StatusTodo, StatusInProgress, StatusGatePassed, StatusIntegrateFailed, StatusDone, StatusBlocked:
		default:
			return fmt.Errorf("%s: invalid status %q", label, t.Status)
		}
		switch strings.TrimSpace(t.Thinking) {
		case "", "low", "medium", "high":
		default:
			return fmt.Errorf("%s: invalid thinking %q", label, t.Thinking)
		}
		if _, err := ResolveTaskTimeout(t.Timeout, 6*time.Minute); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if len(t.TargetedChecks) == 0 && !t.NonTestable && !AllWritableFilesNonCode(t.WritableFiles) {
			// only enforce when writable_files present (strict schema may omit)
			if len(t.WritableFiles) > 0 {
				return fmt.Errorf("%s: targeted_checks must not be empty (set non_testable=true to opt out)", label)
			}
		}
		if t.CommitMessage != "" {
			if err := ValidateCommitMessageWithPolicy(t.CommitMessage, strict.Policy); err != nil {
				return fmt.Errorf("%s: commit_message: %w", label, err)
			}
		}
		for _, chk := range t.TargetedChecks {
			if strings.TrimSpace(chk) == "" {
				return fmt.Errorf("%s: targeted_checks contains empty command", label)
			}
		}
	}
	_ = strict
	return nil
}

// ValidateBranchName checks `git check-ref-format --branch` and rejects direct main/master unless allow_main.
func ValidateBranchName(branch string) error {
	return ValidateBranchNameWithPolicy(branch, nil, false)
}

// ValidateBranchNameWithPolicy validates branch with optional orchestrator policy patterns.
func ValidateBranchNameWithPolicy(branch string, policy *BranchPolicy, allowMain bool) error {
	if err := validateGitBranchFormat(branch); err != nil {
		return err
	}
	if !allowMain && (branch == "main" || branch == "master") {
		return fmt.Errorf("%q: direct main/master branch not allowed", branch)
	}
	if policy != nil {
		if strings.TrimSpace(policy.BranchPattern) != "" {
			re, err := compilePolicyPattern(policy.BranchPattern)
			if err != nil {
				return fmt.Errorf("invalid policy.branch_pattern: %w", err)
			}
			if !re.MatchString(branch) {
				return fmt.Errorf("%q does not match branch pattern %q", branch, policy.BranchPattern)
			}
		}
		for _, term := range policy.ForbiddenTerms {
			if term == "" {
				continue
			}
			if strings.Contains(strings.ToLower(branch), strings.ToLower(term)) {
				return fmt.Errorf("%q contains forbidden term %q", branch, term)
			}
		}
	}
	return nil
}

func validateGitBranchFormat(branch string) error {
	if strings.TrimSpace(branch) == "" {
		return errors.New("branch name must not be empty")
	}
	b := branch
	if strings.HasPrefix(b, "-") {
		return fmt.Errorf("invalid branch %q", branch)
	}
	if strings.ContainsAny(b, " \t\n~^:?*[\\") || strings.Contains(b, "..") || strings.Contains(b, "@{") || b == "@" || strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".") || strings.HasSuffix(b, ".lock") || strings.HasPrefix(b, "/") || strings.HasPrefix(b, ".") || strings.Contains(b, "//") {
		return fmt.Errorf("invalid branch %q: fails git check-ref-format --branch", branch)
	}
	for _, seg := range strings.Split(b, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return fmt.Errorf("invalid branch %q: fails git check-ref-format --branch", branch)
		}
	}
	for _, r := range b {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("invalid branch %q: fails git check-ref-format --branch", branch)
		}
	}
	return nil
}

func compilePolicyPattern(pattern string) (*regexp.Regexp, error) {
	re, err := regexp.Compile("^(?:" + pattern + ")$")
	if err != nil {
		return nil, err
	}
	return re, nil
}

// ValidateCommitMessage checks non-empty and, if policy.commit_pattern configured, matching it.
func ValidateCommitMessage(msg string) error {
	return ValidateCommitMessageWithPolicy(msg, nil)
}

// ValidateCommitMessageWithPolicy validates commit message against optional policy pattern/forbidden terms.
func ValidateCommitMessageWithPolicy(msg string, policy *BranchPolicy) error {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return errors.New("commit message must not be empty")
	}
	if policy != nil {
		if strings.TrimSpace(policy.CommitPattern) != "" {
			re, err := regexp.Compile("^(?:" + policy.CommitPattern + ")$")
			if err != nil {
				return fmt.Errorf("invalid policy.commit_pattern: %w", err)
			}
			if !re.MatchString(trimmed) {
				return fmt.Errorf("commit message %q does not match commit pattern %q", trimmed, policy.CommitPattern)
			}
		}
		for _, term := range policy.ForbiddenTerms {
			if term != "" && strings.Contains(strings.ToLower(trimmed), strings.ToLower(term)) {
				return fmt.Errorf("commit message %q contains forbidden term %q", trimmed, term)
			}
		}
	}
	return nil
}

// PathsOverlap reports whether two allowlist entries overlap after normalization,
// including directory containment and glob patterns.
func PathsOverlap(a, b string) bool {
	a = vcs.NormalizeAllowlistEntry(a)
	b = vcs.NormalizeAllowlistEntry(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if strings.HasSuffix(a, "/") && strings.HasPrefix(b, a) {
		return true
	}
	if strings.HasSuffix(b, "/") && strings.HasPrefix(a, b) {
		return true
	}
	if hasGlobMeta(a) || hasGlobMeta(b) {
		return globPathPatternsOverlap(a, b)
	}
	return false
}

func hasGlobMeta(p string) bool {
	return strings.ContainsAny(p, "*?[")
}

func globPathPatternsOverlap(a, b string) bool {
	if strings.HasSuffix(a, "/") {
		a += "**"
	}
	if strings.HasSuffix(b, "/") {
		b += "**"
	}
	aSegs := strings.Split(a, "/")
	bSegs := strings.Split(b, "/")
	memo := make(map[[2]int]bool)
	seen := make(map[[2]int]bool)
	var match func(i, j int) bool
	match = func(i, j int) bool {
		key := [2]int{i, j}
		if seen[key] {
			return memo[key]
		}
		seen[key] = true
		var ok bool
		switch {
		case i == len(aSegs) && j == len(bSegs):
			ok = true
		case i < len(aSegs) && aSegs[i] == "**":
			ok = match(i+1, j) || (j < len(bSegs) && match(i, j+1))
		case j < len(bSegs) && bSegs[j] == "**":
			ok = match(i, j+1) || (i < len(aSegs) && match(i+1, j))
		case i == len(aSegs) || j == len(bSegs):
			ok = false
		default:
			ok = globSegmentsOverlap(aSegs[i], bSegs[j]) && match(i+1, j+1)
		}
		memo[key] = ok
		return ok
	}
	return match(0, 0)
}

func globSegmentsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	aGlob := hasGlobMeta(a)
	bGlob := hasGlobMeta(b)
	if !aGlob && !bGlob {
		return false
	}
	if !aGlob {
		ok, err := path.Match(b, a)
		return err == nil && ok
	}
	if !bGlob {
		ok, err := path.Match(a, b)
		return err == nil && ok
	}
	if a == "*" || b == "*" {
		return true
	}
	aPrefix, aSuffix := globLiteralAffixes(a)
	bPrefix, bSuffix := globLiteralAffixes(b)
	if !strings.HasPrefix(aPrefix, bPrefix) && !strings.HasPrefix(bPrefix, aPrefix) {
		return false
	}
	if !strings.HasSuffix(aSuffix, bSuffix) && !strings.HasSuffix(bSuffix, aSuffix) {
		return false
	}
	return true
}

func globLiteralAffixes(p string) (prefix, suffix string) {
	const meta = "*?["
	i := 0
	for i < len(p) && !strings.ContainsRune(meta, rune(p[i])) {
		i++
	}
	prefix = p[:i]
	j := len(p)
	for j > i && !strings.ContainsRune("*?[]", rune(p[j-1])) {
		j--
	}
	suffix = p[j:]
	return prefix, suffix
}

// OverlapsAnyTask reports whether candidate's writable_files overlap any task in others.
func OverlapsAnyTask(candidate Task, others []Task) bool {
	for _, other := range others {
		for _, a := range candidate.WritableFiles {
			for _, b := range other.WritableFiles {
				if PathsOverlap(a, b) {
					return true
				}
			}
		}
	}
	return false
}

// AssertDisjointWritableFiles verifies no two tasks in tasks share overlapping writable_files.
func AssertDisjointWritableFiles(tasks []Task) error {
	type owner struct {
		taskID string
		entry  string
	}
	seen := make([]owner, 0)
	for _, t := range tasks {
		for _, raw := range t.WritableFiles {
			norm := vcs.NormalizeAllowlistEntry(raw)
			for _, prev := range seen {
				if prev.taskID == t.ID {
					continue
				}
				if PathsOverlap(norm, prev.entry) {
					return fmt.Errorf("writable_files overlap between %s (%q) and %s (%q)",
						prev.taskID, prev.entry, t.ID, norm)
				}
			}
			seen = append(seen, owner{taskID: t.ID, entry: norm})
		}
	}
	return nil
}

// AssertDAGSiblingDisjointWritableFiles checks that non-ancestor/descendant tasks do not overlap writable_files.
func AssertDAGSiblingDisjointWritableFiles(tasks []Task) error {
	idxByID := make(map[string]int, len(tasks))
	for i, t := range tasks {
		idxByID[t.ID] = i
	}
	n := len(tasks)
	anc := make([][]bool, n)
	for i := range anc {
		anc[i] = make([]bool, n)
	}
	for i, t := range tasks {
		var stack []string
		stack = append(stack, t.DependsOn...)
		visited := make(map[string]bool)
		for len(stack) > 0 {
			dep := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if visited[dep] {
				continue
			}
			visited[dep] = true
			if depIdx, ok := idxByID[dep]; ok {
				anc[depIdx][i] = true
				stack = append(stack, tasks[depIdx].DependsOn...)
			}
		}
	}

	for i := 0; i < n; i++ {
		if tasks[i].Status == StatusDone {
			continue
		}
		for j := i + 1; j < n; j++ {
			if tasks[j].Status == StatusDone {
				continue
			}
			if anc[i][j] || anc[j][i] {
				continue
			}
			if err := AssertDisjointWritableFiles([]Task{tasks[i], tasks[j]}); err != nil {
				return fmt.Errorf("parallel DAG %v without dependency ordering", err)
			}
		}
	}
	return nil
}

// SelectWaves groups pending tasks (or targetID) by wave number.
func SelectWaves(tasks []Task, targetID string) (WavePlan, error) {
	wp := WavePlan{ByWave: make(map[int][]int)}
	foundTarget := false
	for i, t := range tasks {
		if targetID != "" {
			if t.ID != targetID {
				continue
			}
			foundTarget = true
		} else if t.Status == StatusDone {
			continue
		}
		if _, exists := wp.ByWave[t.Wave]; !exists {
			wp.Order = append(wp.Order, t.Wave)
		}
		wp.ByWave[t.Wave] = append(wp.ByWave[t.Wave], i)
	}
	if targetID != "" && !foundTarget {
		return wp, fmt.Errorf("task %q not found in plan", targetID)
	}
	sort.Ints(wp.Order)
	return wp, nil
}

// AllTasksDone reports whether every task in tasks has StatusDone.
func AllTasksDone(tasks []Task) bool {
	if len(tasks) == 0 {
		return false
	}
	for _, t := range tasks {
		if t.Status != StatusDone {
			return false
		}
	}
	return true
}

// IsWaveComplete reports whether every task in waveNum has StatusDone.
func IsWaveComplete(tasks []Task, waveNum int) bool {
	for _, t := range tasks {
		if t.Wave == waveNum && t.Status != StatusDone {
			return false
		}
	}
	return true
}

// ResetInProgressTasks resets IN_PROGRESS tasks back to TODO and saves planPath.
func ResetInProgressTasks(planPath string, p *Plan, planMu *sync.Mutex) {
	ResetInProgressTasksWithSaver(planPath, p, planMu, nil)
}

// ResetInProgressTasksWithSaver resets IN_PROGRESS tasks back to TODO and coordinates persistence with saver.
func ResetInProgressTasksWithSaver(planPath string, p *Plan, planMu *sync.Mutex, saver *PlanSaver) {
	planMu.Lock()
	defer planMu.Unlock()
	changed := false
	for i := range p.Tasks {
		if p.Tasks[i].Status == StatusInProgress {
			p.Tasks[i].Status = StatusTodo
			changed = true
		}
	}
	if !changed {
		return
	}
	if saver != nil {
		_ = saver.Close(p)
		return
	}
	_ = SavePlan(planPath, p)
}

// ResolveTaskTimeout parses taskTimeout or falls back to defaultTimeout (6m if <= 0).
func ResolveTaskTimeout(taskTimeout string, defaultTimeout time.Duration) (time.Duration, error) {
	trimmed := strings.TrimSpace(taskTimeout)
	if trimmed == "" {
		if defaultTimeout <= 0 {
			return 6 * time.Minute, nil
		}
		return defaultTimeout, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("invalid timeout %q: %w", trimmed, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("timeout %q must be > 0", trimmed)
	}
	return d, nil
}

// ResolveThinking escalates thinking budget by attempt number.
func ResolveThinking(base string, attempt int) string {
	b := strings.ToLower(strings.TrimSpace(base))
	if b == "" {
		b = "low"
	}
	if attempt >= 3 {
		return "high"
	}
	if attempt >= 2 && b == "low" {
		return "medium"
	}
	return b
}

// ResolveModel selects the model for attempt without repeated-error escalation.
func ResolveModel(planModel, escalationModel, taskModel string, attempt int) string {
	return ResolveModelForAttempt(planModel, escalationModel, taskModel, attempt, false)
}

// ResolveModelForAttempt selects the model for attempt, escalating on attempt >= 3 or repeated errors.
func ResolveModelForAttempt(planModel, escalationModel, taskModel string, attempt int, repeatedErr bool) string {
	if (attempt >= 3 || (attempt >= 2 && repeatedErr)) && strings.TrimSpace(escalationModel) != "" {
		return strings.TrimSpace(escalationModel)
	}
	if strings.TrimSpace(taskModel) != "" {
		return strings.TrimSpace(taskModel)
	}
	return strings.TrimSpace(planModel)
}

// ResolveRunnerAndModelForAttempt selects the effective runner and model for a given attempt,
// supporting task/plan escalation_chain, fallback_runner/fallback_model, and legacy escalation_model.
func ResolveRunnerAndModelForAttempt(p *Plan, t Task, defaultRunner string, attempt int, repeatedErr bool) (string, string) {
	baseRunner := ResolveTaskRunner(t, p, defaultRunner)
	planModel := ""
	planEscalationModel := ""
	planFallbackRunner := ""
	planFallbackModel := ""
	var planChain []EscalationTarget
	if p != nil {
		planModel = p.Model
		planEscalationModel = p.EscalationModel
		planFallbackRunner = p.FallbackRunner
		planFallbackModel = p.FallbackModel
		planChain = p.EscalationChain
	}
	baseModel := strings.TrimSpace(t.Model)
	if baseModel == "" {
		baseModel = strings.TrimSpace(planModel)
	}
	if attempt < 2 {
		return baseRunner, baseModel
	}

	var chain []EscalationTarget
	switch {
	case len(t.EscalationChain) > 0:
		chain = t.EscalationChain
	case strings.TrimSpace(t.FallbackRunner) != "" || strings.TrimSpace(t.FallbackModel) != "":
		chain = []EscalationTarget{{Runner: t.FallbackRunner, Model: t.FallbackModel}}
	case len(planChain) > 0:
		chain = planChain
	case strings.TrimSpace(planFallbackRunner) != "" || strings.TrimSpace(planFallbackModel) != "":
		chain = []EscalationTarget{{Runner: planFallbackRunner, Model: planFallbackModel}}
	default:
		return baseRunner, ResolveModelForAttempt(planModel, planEscalationModel, t.Model, attempt, repeatedErr)
	}

	idx := attempt - 2
	if idx >= len(chain) {
		idx = len(chain) - 1
	}
	target := chain[idx]
	runner := strings.TrimSpace(target.Runner)
	if runner == "" {
		runner = baseRunner
	}
	model := strings.TrimSpace(target.Model)
	if model == "" {
		model = baseModel
	}
	return runner, model
}

// NeedsNodeModules reports whether a task likely requires node_modules symlinked in its worktree.
func NeedsNodeModules(t Task) bool {
	if t.NeedsNodeModules {
		return true
	}
	for _, f := range t.WritableFiles {
		norm := vcs.NormalizeRelPath(f)
		if norm == "web" || strings.HasPrefix(norm, "web/") {
			return true
		}
	}
	for _, c := range t.TargetedChecks {
		lc := strings.ToLower(c)
		if strings.Contains(lc, "pnpm ") || strings.Contains(lc, "npm ") || strings.Contains(lc, "playwright") {
			return true
		}
	}
	return false
}

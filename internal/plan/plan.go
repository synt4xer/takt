package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/synt4xer/takt/internal/worker"
)

const (
	StatusTodo            = "TODO"
	StatusInProgress      = "IN_PROGRESS"
	StatusGatePassed      = "GATE_PASSED"
	StatusIntegrateFailed = "INTEGRATE_FAILED"
	StatusDone            = "DONE"
	StatusBlocked         = "BLOCKED"
)

// UsageMetrics aliases worker.UsageMetrics so plan, worker, and UI share one type.
type UsageMetrics = worker.UsageMetrics

// RunnerSpec aliases worker.RunnerSpec for declarative runner configs in orchestrator.json.
type RunnerSpec = worker.RunnerSpec

// EscalationTarget specifies a fallback runner and/or model for retry escalation.
type EscalationTarget struct {
	Runner string `json:"runner,omitempty"`
	Model  string `json:"model,omitempty"`
}

type Plan struct {
	Schema           string             `json:"$schema,omitempty"`
	FeatureBranch    string             `json:"feature_branch"`
	BaseCommit       string             `json:"base_commit"`
	Model            string             `json:"model"`
	Runner           string             `json:"runner,omitempty"`
	RunnerOverride   string             `json:"-"`
	EscalationModel  string             `json:"escalation_model,omitempty"`
	FallbackRunner   string             `json:"fallback_runner,omitempty"`
	FallbackModel    string             `json:"fallback_model,omitempty"`
	EscalationChain  []EscalationTarget `json:"escalation_chain,omitempty"`
	AuditorModel     string             `json:"auditor_model,omitempty"`
	AuditorRunner    string             `json:"auditor_runner,omitempty"`
	SharedContext    []string           `json:"shared_context,omitempty"`
	ExcludeRules     []string           `json:"exclude_rules"`
	ForceInlineRules []string           `json:"force_inline_rules"`
	WaveChecks       []string           `json:"wave_checks,omitempty"`
	FinalChecks      []string           `json:"final_checks"`
	WorktreeCopies   []string           `json:"worktree_copies,omitempty"`
	WorktreeSetupCmd string             `json:"worktree_setup_cmd,omitempty"`
	Tasks            []Task             `json:"tasks"`
}

type RepoConfig struct {
	Model            string                `json:"model,omitempty"`
	Runner           string                `json:"runner,omitempty"`
	Runners          map[string]RunnerSpec `json:"runners,omitempty"`
	DefaultModel     string                `json:"default_model,omitempty"`
	EscalationModel  string                `json:"escalation_model,omitempty"`
	FallbackRunner   string                `json:"fallback_runner,omitempty"`
	FallbackModel    string                `json:"fallback_model,omitempty"`
	EscalationChain  []EscalationTarget    `json:"escalation_chain,omitempty"`
	AuditorModel     string                `json:"auditor_model,omitempty"`
	AuditorRunner    string                `json:"auditor_runner,omitempty"`
	SharedContext    []string              `json:"shared_context,omitempty"`
	ExcludeRules     []string              `json:"exclude_rules,omitempty"`
	ForceInlineRules []string              `json:"force_inline_rules,omitempty"`
	WaveChecks       []string              `json:"wave_checks,omitempty"`
	FinalChecks      []string              `json:"final_checks,omitempty"`
	WorktreeCopies   []string              `json:"worktree_copies,omitempty"`
	WorktreeSetupCmd string                `json:"worktree_setup_cmd,omitempty"`
}

type Task struct {
	ID                 string             `json:"id"`
	Wave               int                `json:"wave"`
	DependsOn          []string           `json:"depends_on,omitempty"`
	Title              string             `json:"title"`
	Status             string             `json:"status"`
	Attempts           int                `json:"attempts"`
	Thinking           string             `json:"thinking"`
	Model              string             `json:"model,omitempty"`
	Runner             string             `json:"runner,omitempty"`
	FallbackRunner     string             `json:"fallback_runner,omitempty"`
	FallbackModel      string             `json:"fallback_model,omitempty"`
	EscalationChain    []EscalationTarget `json:"escalation_chain,omitempty"`
	Timeout            string             `json:"timeout,omitempty"`
	CommitMessage      string             `json:"commit_message"`
	WritableFiles      []string           `json:"writable_files"`
	ContextFiles       []string           `json:"context_files"`
	Requirements       []string           `json:"requirements"`
	AcceptanceCriteria []string           `json:"acceptance_criteria"`
	TargetedChecks     []string           `json:"targeted_checks"`
	NeedsNodeModules   bool               `json:"needs_node_modules"`
	NonTestable        bool               `json:"non_testable,omitempty"`
	WorktreeCopies     []string           `json:"worktree_copies,omitempty"`
	CommitHash         string             `json:"commit_hash"`
	LastError          string             `json:"last_error"`
	DurationSec        float64            `json:"duration_sec,omitempty"`
	Usage              *UsageMetrics      `json:"usage,omitempty"`
}

// LoadRepoConfig reads .agents/orchestrator.json if it exists.
func LoadRepoConfig(repoRoot string) (*RepoConfig, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return nil, nil
	}
	cfgPath := filepath.Join(repoRoot, ".agents", "orchestrator.json")
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read repo config %q: %w", cfgPath, err)
	}
	var rc RepoConfig
	if err := json.Unmarshal(data, &rc); err != nil {
		return nil, fmt.Errorf("parse repo config %q: %w", cfgPath, err)
	}
	return &rc, nil
}

// ApplyRepoConfigDefaults fills empty plan fields from RepoConfig.
func ApplyRepoConfigDefaults(p *Plan, rc *RepoConfig) {
	if p == nil || rc == nil {
		return
	}
	if strings.TrimSpace(p.Model) == "" {
		if strings.TrimSpace(rc.Model) != "" {
			p.Model = strings.TrimSpace(rc.Model)
		} else if strings.TrimSpace(rc.DefaultModel) != "" {
			p.Model = strings.TrimSpace(rc.DefaultModel)
		}
	}
	if strings.TrimSpace(p.Runner) == "" && strings.TrimSpace(rc.Runner) != "" {
		p.Runner = strings.TrimSpace(rc.Runner)
	}
	if strings.TrimSpace(p.EscalationModel) == "" && strings.TrimSpace(rc.EscalationModel) != "" {
		p.EscalationModel = strings.TrimSpace(rc.EscalationModel)
	}
	if strings.TrimSpace(p.FallbackRunner) == "" && strings.TrimSpace(rc.FallbackRunner) != "" {
		p.FallbackRunner = strings.TrimSpace(rc.FallbackRunner)
	}
	if strings.TrimSpace(p.FallbackModel) == "" && strings.TrimSpace(rc.FallbackModel) != "" {
		p.FallbackModel = strings.TrimSpace(rc.FallbackModel)
	}
	if len(p.EscalationChain) == 0 && len(rc.EscalationChain) > 0 {
		p.EscalationChain = append([]EscalationTarget(nil), rc.EscalationChain...)
	}
	if strings.TrimSpace(p.AuditorModel) == "" && strings.TrimSpace(rc.AuditorModel) != "" {
		p.AuditorModel = strings.TrimSpace(rc.AuditorModel)
	}
	if strings.TrimSpace(p.AuditorRunner) == "" && strings.TrimSpace(rc.AuditorRunner) != "" {
		p.AuditorRunner = strings.TrimSpace(rc.AuditorRunner)
	}
	if len(p.SharedContext) == 0 && len(rc.SharedContext) > 0 {
		p.SharedContext = append([]string(nil), rc.SharedContext...)
	}
	if len(p.ExcludeRules) == 0 && len(rc.ExcludeRules) > 0 {
		p.ExcludeRules = append([]string(nil), rc.ExcludeRules...)
	}
	if len(p.ForceInlineRules) == 0 && len(rc.ForceInlineRules) > 0 {
		p.ForceInlineRules = append([]string(nil), rc.ForceInlineRules...)
	}
	if len(p.WaveChecks) == 0 && len(rc.WaveChecks) > 0 {
		p.WaveChecks = append([]string(nil), rc.WaveChecks...)
	}
	if len(p.FinalChecks) == 0 && len(rc.FinalChecks) > 0 {
		p.FinalChecks = append([]string(nil), rc.FinalChecks...)
	}
	if len(p.WorktreeCopies) == 0 && len(rc.WorktreeCopies) > 0 {
		p.WorktreeCopies = append([]string(nil), rc.WorktreeCopies...)
	}
	if strings.TrimSpace(p.WorktreeSetupCmd) == "" && strings.TrimSpace(rc.WorktreeSetupCmd) != "" {
		p.WorktreeSetupCmd = strings.TrimSpace(rc.WorktreeSetupCmd)
	}
}

// HasDependencies reports whether any task specifies explicit depends_on edges.
func HasDependencies(tasks []Task) bool {
	for _, t := range tasks {
		if len(t.DependsOn) > 0 {
			return true
		}
	}
	return false
}

// SynthesizeWaveDependencies converts wave-ordered tasks without explicit depends_on
// into an equivalent DAG where every task in wave W depends on all tasks in the
// immediately preceding wave, unifying wave execution as a special case of the DAG scheduler.
func SynthesizeWaveDependencies(tasks []Task) []Task {
	out := make([]Task, len(tasks))
	copy(out, tasks)
	if HasDependencies(out) {
		return out
	}
	byWave := make(map[int][]string)
	var waves []int
	for _, t := range out {
		if _, seen := byWave[t.Wave]; !seen {
			waves = append(waves, t.Wave)
		}
		byWave[t.Wave] = append(byWave[t.Wave], t.ID)
	}
	sort.Ints(waves)
	if len(waves) <= 1 {
		return out
	}
	prevWaveFor := make(map[int][]string, len(waves))
	for i := 1; i < len(waves); i++ {
		prevWaveFor[waves[i]] = append([]string(nil), byWave[waves[i-1]]...)
	}
	for i := range out {
		if deps, ok := prevWaveFor[out[i].Wave]; ok && len(deps) > 0 {
			out[i].DependsOn = append([]string(nil), deps...)
		}
	}
	return out
}

// ValidateDAG checks for unknown dependency IDs, self-dependencies, and cycles.
func ValidateDAG(tasks []Task) error {
	byID := make(map[string]Task, len(tasks))
	for _, t := range tasks {
		if t.ID != "" {
			byID[t.ID] = t
		}
	}
	for _, t := range tasks {
		for _, dep := range t.DependsOn {
			if dep == t.ID {
				return fmt.Errorf("task %s cannot depend on itself", t.ID)
			}
			if _, ok := byID[dep]; !ok {
				return fmt.Errorf("task %s depends on unknown task %q", t.ID, dep)
			}
		}
	}
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := make(map[string]int, len(tasks))
	var visit func(id string) error
	visit = func(id string) error {
		switch state[id] {
		case visiting:
			return fmt.Errorf("dependency cycle detected involving task %s", id)
		case visited:
			return nil
		}
		state[id] = visiting
		for _, dep := range byID[id].DependsOn {
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[id] = visited
		return nil
	}
	for _, t := range tasks {
		if t.ID != "" && state[t.ID] == unvisited {
			if err := visit(t.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// ResolveTaskRunner returns the effective runner name for a task
// (plan override -> task.Runner -> plan.Runner -> defaultRunner -> "pi").
func ResolveTaskRunner(t Task, p *Plan, defaultRunner string) string {
	if p != nil {
		if r := strings.TrimSpace(p.RunnerOverride); r != "" {
			return r
		}
	}
	if r := strings.TrimSpace(t.Runner); r != "" {
		return r
	}
	if p != nil {
		if r := strings.TrimSpace(p.Runner); r != "" {
			return r
		}
	}
	if r := strings.TrimSpace(defaultRunner); r != "" {
		return r
	}
	return "pi"
}

// ResolveAuditorRunner returns the effective runner name for cross-model auditing
// (plan.AuditorRunner -> plan override -> plan.Runner -> defaultRunner -> "pi").
func ResolveAuditorRunner(p *Plan, defaultRunner string) string {
	if p != nil {
		if r := strings.TrimSpace(p.AuditorRunner); r != "" {
			return r
		}
		if r := strings.TrimSpace(p.RunnerOverride); r != "" {
			return r
		}
		if r := strings.TrimSpace(p.Runner); r != "" {
			return r
		}
	}
	if r := strings.TrimSpace(defaultRunner); r != "" {
		return r
	}
	return "pi"
}

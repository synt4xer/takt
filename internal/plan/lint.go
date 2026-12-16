package plan

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/synt4xer/takt/internal/vcs"
)

// LintIssue represents a single diagnostic produced by LintPlan.
type LintIssue struct {
	Severity   string `json:"severity"` // "error", "warning", "info"
	Code       string `json:"code"`
	TaskID     string `json:"task_id,omitempty"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion,omitempty"`
}

// PlanMetrics summarizes parallelism and critical-path properties of a Plan.
type PlanMetrics struct {
	TotalTasks         int      `json:"total_tasks"`
	PendingTasks       int      `json:"pending_tasks"`
	WaveCount          int      `json:"wave_count"`
	CriticalPathDepth  int      `json:"critical_path_depth"`
	CriticalPath       []string `json:"critical_path,omitempty"`
	MaxWaveParallelism int      `json:"max_wave_parallelism"`
	BottleneckTasks    []string `json:"bottleneck_tasks,omitempty"`
	SchedulingMode     string   `json:"scheduling_mode"`
}

// LintReport is the structured output of LintPlan.
type LintReport struct {
	Valid   bool        `json:"valid"`
	Issues  []LintIssue `json:"issues,omitempty"`
	Metrics PlanMetrics `json:"metrics"`
}

// OptimizeResult describes the changes and metric deltas produced by OptimizePlan.
type OptimizeResult struct {
	Modified      bool        `json:"modified"`
	Changes       []string    `json:"changes,omitempty"`
	BeforeMetrics PlanMetrics `json:"before_metrics"`
	AfterMetrics  PlanMetrics `json:"after_metrics"`
}

// LintPlan inspects p for schema errors, parallel writable_files overlaps,
// missing checks/criteria, wide scopes, and wave compaction opportunities.
func LintPlan(p *Plan) LintReport {
	var issues []LintIssue
	if p == nil {
		return LintReport{
			Valid: false,
			Issues: []LintIssue{{
				Severity: "error",
				Code:     "nil_plan",
				Message:  "plan is nil",
			}},
		}
	}

	if err := ValidatePlan(p); err != nil {
		issues = append(issues, LintIssue{
			Severity: "error",
			Code:     "schema_error",
			Message:  err.Error(),
		})
	}

	idxByID := make(map[string]int, len(p.Tasks))
	for i, t := range p.Tasks {
		idxByID[t.ID] = i
	}

	useDAG := HasDependencies(p.Tasks)

	// Check parallel writable_files overlaps.
	if useDAG {
		anc := buildAncestorMatrix(p.Tasks, idxByID)
		for i := 0; i < len(p.Tasks); i++ {
			if p.Tasks[i].Status == StatusDone {
				continue
			}
			for j := i + 1; j < len(p.Tasks); j++ {
				if p.Tasks[j].Status == StatusDone {
					continue
				}
				if anc[i][j] || anc[j][i] {
					continue
				}
				if overlapMsg, ok := findTaskPairOverlap(p.Tasks[i], p.Tasks[j]); ok {
					issues = append(issues, LintIssue{
						Severity:   "error",
						Code:       "writable_overlap",
						TaskID:     p.Tasks[j].ID,
						Message:    overlapMsg,
						Suggestion: fmt.Sprintf("Add %q to %s.depends_on or run takt plan-optimize -write", p.Tasks[i].ID, p.Tasks[j].ID),
					})
				}
			}
		}
	} else {
		waves := make(map[int][]Task)
		var waveNums []int
		for _, t := range p.Tasks {
			if _, ok := waves[t.Wave]; !ok {
				waveNums = append(waveNums, t.Wave)
			}
			waves[t.Wave] = append(waves[t.Wave], t)
		}
		sort.Ints(waveNums)
		for _, w := range waveNums {
			wt := waves[w]
			for i := 0; i < len(wt); i++ {
				for j := i + 1; j < len(wt); j++ {
					if overlapMsg, ok := findTaskPairOverlap(wt[i], wt[j]); ok {
						issues = append(issues, LintIssue{
							Severity:   "error",
							Code:       "writable_overlap",
							TaskID:     wt[j].ID,
							Message:    fmt.Sprintf("wave %d: %s", w, overlapMsg),
							Suggestion: fmt.Sprintf("Move %s to a later wave or add %q to depends_on via takt plan-optimize -write", wt[j].ID, wt[i].ID),
						})
					}
				}
			}
		}
	}

	// Per-task quality and wave ordering checks.
	for _, t := range p.Tasks {
		if !t.NonTestable && countNonEmptyStrings(t.TargetedChecks) == 0 {
			issues = append(issues, LintIssue{
				Severity:   "warning",
				Code:       "missing_targeted_checks",
				TaskID:     t.ID,
				Message:    fmt.Sprintf("task %s has no targeted_checks and non_testable=false", t.ID),
				Suggestion: "Add a fast targeted_check command (e.g., go test ./pkg/...)",
			})
		}
		if len(t.AcceptanceCriteria) == 0 {
			issues = append(issues, LintIssue{
				Severity:   "warning",
				Code:       "missing_acceptance_criteria",
				TaskID:     t.ID,
				Message:    fmt.Sprintf("task %s has no acceptance_criteria", t.ID),
				Suggestion: "Add concrete acceptance_criteria to guide worker and verifier",
			})
		}
		if len(t.WritableFiles) > 10 {
			issues = append(issues, LintIssue{
				Severity:   "warning",
				Code:       "wide_writable_scope",
				TaskID:     t.ID,
				Message:    fmt.Sprintf("task %s declares %d writable_files (>10)", t.ID, len(t.WritableFiles)),
				Suggestion: "Consider splitting into smaller tasks to reduce merge conflict risk",
			})
		}
		if len(t.ContextFiles) > 20 {
			issues = append(issues, LintIssue{
				Severity:   "warning",
				Code:       "wide_context_scope",
				TaskID:     t.ID,
				Message:    fmt.Sprintf("task %s declares %d context_files (>20)", t.ID, len(t.ContextFiles)),
				Suggestion: "Trim context_files or rely on automatic context packing",
			})
		}

		if len(t.DependsOn) > 0 {
			maxDepWave := 0
			for _, depID := range t.DependsOn {
				if depIdx, ok := idxByID[depID]; ok {
					if p.Tasks[depIdx].Wave >= t.Wave {
						issues = append(issues, LintIssue{
							Severity:   "warning",
							Code:       "wave_dependency_inversion",
							TaskID:     t.ID,
							Message:    fmt.Sprintf("task %s (wave %d) depends_on %s (wave %d)", t.ID, t.Wave, depID, p.Tasks[depIdx].Wave),
							Suggestion: fmt.Sprintf("Set %s.wave >= %d or run takt plan-optimize -write", t.ID, p.Tasks[depIdx].Wave+1),
						})
					}
					if p.Tasks[depIdx].Wave > maxDepWave {
						maxDepWave = p.Tasks[depIdx].Wave
					}
				}
			}
			if maxDepWave > 0 && t.Wave > maxDepWave+1 {
				issues = append(issues, LintIssue{
					Severity:   "info",
					Code:       "suboptimal_wave",
					TaskID:     t.ID,
					Message:    fmt.Sprintf("task %s is in wave %d but its dependencies finish in wave %d", t.ID, t.Wave, maxDepWave),
					Suggestion: fmt.Sprintf("Compact %s to wave %d via takt plan-optimize -write", t.ID, maxDepWave+1),
				})
			}
		}
	}

	valid := true
	for _, iss := range issues {
		if iss.Severity == "error" {
			valid = false
			break
		}
	}

	return LintReport{
		Valid:   valid,
		Issues:  issues,
		Metrics: computePlanMetrics(p),
	}
}

// OptimizePlan returns a cloned, optimized Plan with parallel writable_files
// collisions serialized via depends_on and wave numbers compacted topologically.
func OptimizePlan(p *Plan) (OptimizeResult, *Plan, error) {
	if p == nil {
		return OptimizeResult{}, nil, fmt.Errorf("plan is nil")
	}
	if err := ValidatePlan(p); err != nil {
		return OptimizeResult{}, nil, err
	}

	raw, err := json.Marshal(p)
	if err != nil {
		return OptimizeResult{}, nil, fmt.Errorf("clone plan: %w", err)
	}
	var out Plan
	if err := json.Unmarshal(raw, &out); err != nil {
		return OptimizeResult{}, nil, fmt.Errorf("clone plan: %w", err)
	}

	before := computePlanMetrics(&out)
	var changes []string

	idxByID := make(map[string]int, len(out.Tasks))
	for i, t := range out.Tasks {
		idxByID[t.ID] = i
	}

	// 1. Serialize any parallel writable_files overlaps by adding deterministic depends_on edges.
	for i := 0; i < len(out.Tasks); i++ {
		for j := i + 1; j < len(out.Tasks); j++ {
			anc := buildAncestorMatrix(out.Tasks, idxByID)
			if anc[i][j] || anc[j][i] {
				continue
			}
			if _, ok := findTaskPairOverlap(out.Tasks[i], out.Tasks[j]); !ok {
				continue
			}
			earlier, later := i, j
			if out.Tasks[j].Wave < out.Tasks[i].Wave {
				earlier, later = j, i
			}
			if !containsString(out.Tasks[later].DependsOn, out.Tasks[earlier].ID) {
				out.Tasks[later].DependsOn = append(out.Tasks[later].DependsOn, out.Tasks[earlier].ID)
				changes = append(changes, fmt.Sprintf("added depends_on %s -> %s to prevent writable_files collision", out.Tasks[earlier].ID, out.Tasks[later].ID))
			}
		}
	}

	// 2. Compact wave numbers topologically: Wave = 1 + max(dep.Wave).
	order, err := topoSortTasks(out.Tasks)
	if err != nil {
		return OptimizeResult{}, nil, err
	}
	newWave := make(map[string]int, len(out.Tasks))
	for _, idx := range order {
		t := &out.Tasks[idx]
		w := 1
		for _, depID := range t.DependsOn {
			if dw := newWave[depID]; dw+1 > w {
				w = dw + 1
			}
		}
		newWave[t.ID] = w
		if t.Wave != w {
			changes = append(changes, fmt.Sprintf("compacted %s wave %d -> %d", t.ID, t.Wave, w))
			t.Wave = w
		}
	}

	after := computePlanMetrics(&out)
	return OptimizeResult{
		Modified:      len(changes) > 0,
		Changes:       changes,
		BeforeMetrics: before,
		AfterMetrics:  after,
	}, &out, nil
}

func findTaskPairOverlap(a, b Task) (string, bool) {
	for _, rawA := range a.WritableFiles {
		normA := vcs.NormalizeAllowlistEntry(rawA)
		for _, rawB := range b.WritableFiles {
			normB := vcs.NormalizeAllowlistEntry(rawB)
			if PathsOverlap(normA, normB) {
				return fmt.Sprintf("writable_files overlap between %s (%q) and %s (%q)", a.ID, normA, b.ID, normB), true
			}
		}
	}
	return "", false
}

func buildAncestorMatrix(tasks []Task, idxByID map[string]int) [][]bool {
	n := len(tasks)
	anc := make([][]bool, n)
	for i := range anc {
		anc[i] = make([]bool, n)
	}
	for i, t := range tasks {
		stack := append([]string(nil), t.DependsOn...)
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
	return anc
}

func topoSortTasks(tasks []Task) ([]int, error) {
	n := len(tasks)
	idxByID := make(map[string]int, n)
	for i, t := range tasks {
		idxByID[t.ID] = i
	}
	inDegree := make([]int, n)
	dependents := make([][]int, n)
	for i, t := range tasks {
		for _, depID := range t.DependsOn {
			depIdx, ok := idxByID[depID]
			if !ok {
				return nil, fmt.Errorf("task %s depends on unknown task %s", t.ID, depID)
			}
			inDegree[i]++
			dependents[depIdx] = append(dependents[depIdx], i)
		}
	}
	var queue []int
	for i := 0; i < n; i++ {
		if inDegree[i] == 0 {
			queue = append(queue, i)
		}
	}
	var order []int
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		order = append(order, cur)
		for _, next := range dependents[cur] {
			inDegree[next]--
			if inDegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if len(order) != n {
		return nil, fmt.Errorf("dependency cycle detected in tasks")
	}
	return order, nil
}

func computePlanMetrics(p *Plan) PlanMetrics {
	mode := "wave"
	if HasDependencies(p.Tasks) {
		mode = "dag"
	}
	pending := 0
	waveCounts := make(map[int]int)
	for _, t := range p.Tasks {
		if t.Status != StatusDone {
			pending++
		}
		waveCounts[t.Wave]++
	}
	maxPar := 0
	for _, c := range waveCounts {
		if c > maxPar {
			maxPar = c
		}
	}

	cpDepth, cpPath, bottlenecks := computeCriticalPathAndBottlenecks(p.Tasks)

	return PlanMetrics{
		TotalTasks:         len(p.Tasks),
		PendingTasks:       pending,
		WaveCount:          len(waveCounts),
		CriticalPathDepth:  cpDepth,
		CriticalPath:       cpPath,
		MaxWaveParallelism: maxPar,
		BottleneckTasks:    bottlenecks,
		SchedulingMode:     mode,
	}
}

func computeCriticalPathAndBottlenecks(tasks []Task) (int, []string, []string) {
	if len(tasks) == 0 {
		return 0, nil, nil
	}
	order, err := topoSortTasks(tasks)
	if err != nil {
		return 0, nil, nil
	}
	idxByID := make(map[string]int, len(tasks))
	for i, t := range tasks {
		idxByID[t.ID] = i
	}
	depth := make([]int, len(tasks))
	prev := make([]int, len(tasks))
	for i := range prev {
		prev[i] = -1
	}
	bestIdx := 0
	for _, i := range order {
		d := 1
		pIdx := -1
		for _, depID := range tasks[i].DependsOn {
			if depIdx, ok := idxByID[depID]; ok {
				if depth[depIdx]+1 > d {
					d = depth[depIdx] + 1
					pIdx = depIdx
				}
			}
		}
		depth[i] = d
		prev[i] = pIdx
		if depth[i] > depth[bestIdx] {
			bestIdx = i
		}
	}

	var path []string
	for cur := bestIdx; cur != -1; cur = prev[cur] {
		path = append(path, tasks[cur].ID)
	}
	for l, r := 0, len(path)-1; l < r; l, r = l+1, r-1 {
		path[l], path[r] = path[r], path[l]
	}

	// Bottlenecks: tasks that transitively unblock >= 2 downstream tasks.
	anc := buildAncestorMatrix(tasks, idxByID)
	var bottlenecks []string
	for i, t := range tasks {
		fanout := 0
		for j := range tasks {
			if anc[i][j] {
				fanout++
			}
		}
		if fanout >= 2 {
			bottlenecks = append(bottlenecks, fmt.Sprintf("%s (unblocks %d)", t.ID, fanout))
		}
	}
	return depth[bestIdx], path, bottlenecks
}

func countNonEmptyStrings(items []string) int {
	n := 0
	for _, s := range items {
		if strings.TrimSpace(s) != "" {
			n++
		}
	}
	return n
}

func containsString(items []string, target string) bool {
	for _, s := range items {
		if s == target {
			return true
		}
	}
	return false
}

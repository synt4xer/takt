package plan

import (
	"slices"
	"testing"
)

func hasLintCode(rep LintReport, code string) bool {
	for _, iss := range rep.Issues {
		if iss.Code == code {
			return true
		}
	}
	return false
}

func TestLintPlanDetectsOverlapAndWarnings(t *testing.T) {
	p := &Plan{
		FeatureBranch: "feat/test",
		Tasks: []Task{
			{
				ID:            "T1",
				Wave:          1,
				Status:        StatusTodo,
				WritableFiles: []string{"internal/api/"},
				Requirements:  []string{"add endpoint"},
			},
			{
				ID:                 "T2",
				Wave:               1,
				Status:             StatusTodo,
				DependsOn:          []string{},
				WritableFiles:      []string{"internal/api/handler.go"},
				TargetedChecks:     []string{"go test ./internal/api/..."},
				AcceptanceCriteria: []string{"endpoint returns 200"},
				Requirements:       []string{"update handler"},
			},
			{
				ID:                 "T3",
				Wave:               2,
				Status:             StatusTodo,
				DependsOn:          []string{"T1"},
				WritableFiles:      []string{"internal/api/extra.go"},
				TargetedChecks:     []string{"go test ./internal/api/..."},
				AcceptanceCriteria: []string{"extra ok"},
			},
		},
	}

	rep := LintPlan(p)
	if rep.Valid {
		t.Fatalf("expected LintPlan to be invalid due to writable_overlap")
	}
	if !hasLintCode(rep, "writable_overlap") {
		t.Fatalf("expected writable_overlap issue, got %+v", rep.Issues)
	}
	if !hasLintCode(rep, "missing_targeted_checks") {
		t.Fatalf("expected missing_targeted_checks warning for T1, got %+v", rep.Issues)
	}
	if !hasLintCode(rep, "missing_acceptance_criteria") {
		t.Fatalf("expected missing_acceptance_criteria warning for T1, got %+v", rep.Issues)
	}
}

func TestLintPlanWaveInversionAndCriticalPath(t *testing.T) {
	p := &Plan{
		FeatureBranch: "feat/test",
		Tasks: []Task{
			{
				ID:                 "T1",
				Wave:               1,
				Status:             StatusTodo,
				WritableFiles:      []string{"a.go"},
				TargetedChecks:     []string{"go test ./..."},
				AcceptanceCriteria: []string{"ok"},
			},
			{
				ID:                 "T2",
				Wave:               1, // inversion: depends on T1 in wave 1
				Status:             StatusTodo,
				DependsOn:          []string{"T1"},
				WritableFiles:      []string{"b.go"},
				TargetedChecks:     []string{"go test ./..."},
				AcceptanceCriteria: []string{"ok"},
			},
			{
				ID:                 "T3",
				Wave:               5, // suboptimal wave: T2 is wave 1 (or 2 after fix)
				Status:             StatusTodo,
				DependsOn:          []string{"T2"},
				WritableFiles:      []string{"c.go"},
				TargetedChecks:     []string{"go test ./..."},
				AcceptanceCriteria: []string{"ok"},
			},
			{
				ID:                 "T4",
				Wave:               2,
				Status:             StatusTodo,
				DependsOn:          []string{"T1"},
				WritableFiles:      []string{"d.go"},
				TargetedChecks:     []string{"go test ./..."},
				AcceptanceCriteria: []string{"ok"},
			},
		},
	}

	rep := LintPlan(p)
	if !hasLintCode(rep, "wave_dependency_inversion") {
		t.Fatalf("expected wave_dependency_inversion issue, got %+v", rep.Issues)
	}
	if !hasLintCode(rep, "suboptimal_wave") {
		t.Fatalf("expected suboptimal_wave info for T3, got %+v", rep.Issues)
	}
	if rep.Metrics.CriticalPathDepth != 3 {
		t.Fatalf("expected critical_path_depth=3, got %d (%v)", rep.Metrics.CriticalPathDepth, rep.Metrics.CriticalPath)
	}
	if !slices.Equal(rep.Metrics.CriticalPath, []string{"T1", "T2", "T3"}) {
		t.Fatalf("unexpected critical path: %v", rep.Metrics.CriticalPath)
	}
	if len(rep.Metrics.BottleneckTasks) == 0 || rep.Metrics.BottleneckTasks[0] != "T1 (unblocks 3)" {
		t.Fatalf("expected T1 (unblocks 3) bottleneck, got %v", rep.Metrics.BottleneckTasks)
	}
}

func TestOptimizePlanSerializesOverlapsAndCompactsWaves(t *testing.T) {
	p := &Plan{
		FeatureBranch: "feat/test",
		Tasks: []Task{
			{
				ID:                 "T1",
				Wave:               1,
				Status:             StatusTodo,
				WritableFiles:      []string{"shared/file.go"},
				TargetedChecks:     []string{"go test ./shared/..."},
				AcceptanceCriteria: []string{"done"},
			},
			{
				ID:                 "T2",
				Wave:               1, // overlaps T1!
				Status:             StatusTodo,
				WritableFiles:      []string{"shared/"},
				TargetedChecks:     []string{"go test ./shared/..."},
				AcceptanceCriteria: []string{"done"},
			},
			{
				ID:                 "T3",
				Wave:               4, // over-spaced wave with no deps!
				Status:             StatusTodo,
				WritableFiles:      []string{"other/file.go"},
				TargetedChecks:     []string{"go test ./other/..."},
				AcceptanceCriteria: []string{"done"},
			},
		},
	}

	res, opt, err := OptimizePlan(p)
	if err != nil {
		t.Fatalf("OptimizePlan failed: %v", err)
	}
	if !res.Modified {
		t.Fatalf("expected OptimizePlan to modify plan")
	}
	// Original plan must remain untouched.
	if len(p.Tasks[1].DependsOn) != 0 || p.Tasks[2].Wave != 4 {
		t.Fatalf("OptimizePlan mutated original plan")
	}

	// Optimized plan must lint cleanly without errors.
	afterLint := LintPlan(opt)
	if !afterLint.Valid {
		t.Fatalf("expected optimized plan to be valid, got issues: %+v", afterLint.Issues)
	}
	if opt.Tasks[1].Wave != 2 {
		t.Fatalf("expected T2 compacted to wave 2 after T1 dependency, got wave %d", opt.Tasks[1].Wave)
	}
	if opt.Tasks[2].Wave != 1 {
		t.Fatalf("expected independent T3 compacted to wave 1, got wave %d", opt.Tasks[2].Wave)
	}
}

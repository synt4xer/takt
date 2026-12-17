package scheduler

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/telemetry"
)

// ComputeDAGPriorityScores computes critical-path depth and direct fan-out count
// for each task in the DAG.
func ComputeDAGPriorityScores(tasks []plan.Task) (map[string]int, map[string]int) {
	children := make(map[string][]string, len(tasks))
	exists := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		exists[t.ID] = true
	}
	for _, t := range tasks {
		for _, dep := range t.DependsOn {
			if exists[dep] {
				children[dep] = append(children[dep], t.ID)
			}
		}
	}

	critDepth := make(map[string]int, len(tasks))
	visiting := make(map[string]bool, len(tasks))
	var calcDepth func(id string) int
	calcDepth = func(id string) int {
		if d, ok := critDepth[id]; ok {
			return d
		}
		if visiting[id] {
			return 1
		}
		visiting[id] = true
		maxChild := 0
		for _, ch := range children[id] {
			if d := calcDepth(ch); d > maxChild {
				maxChild = d
			}
		}
		visiting[id] = false
		critDepth[id] = 1 + maxChild
		return critDepth[id]
	}

	fanOut := make(map[string]int, len(tasks))
	for _, t := range tasks {
		calcDepth(t.ID)
		fanOut[t.ID] = len(children[t.ID])
	}
	return critDepth, fanOut
}

// SelectReadyDAGTasks returns indices into tasks for ready TODO/INTEGRATE_FAILED
// tasks whose dependencies are all DONE, sorted by critical-path depth, fan-out,
// wave, and ID, and filtered for disjoint writable_files within the batch.
func SelectReadyDAGTasks(
	tasks []plan.Task,
	running map[string]bool,
	maxSlots int,
	canRunTogether func(selected []plan.Task, candidate plan.Task) bool,
) []int {
	critDepth, fanOut := ComputeDAGPriorityScores(tasks)
	return SelectReadyDAGTasksWithScores(tasks, running, maxSlots, critDepth, fanOut, canRunTogether)
}

// SelectReadyDAGTasksWithScores is like SelectReadyDAGTasks using precomputed
// critical-path depth and fan-out maps to avoid recomputing DAG scores each tick.
// Optional arguments may include a func(selected []plan.Task, candidate plan.Task) bool
// overlap predicate and a map[string]float64 of historical package p75 durations
// used as the LPT tie-breaker after critical-path depth.
func SelectReadyDAGTasksWithScores(
	tasks []plan.Task,
	running map[string]bool,
	maxSlots int,
	critDepth map[string]int,
	fanOut map[string]int,
	opts ...any,
) []int {
	var canRunTogether func(selected []plan.Task, candidate plan.Task) bool
	var packageP75 map[string]float64
	for _, opt := range opts {
		switch v := opt.(type) {
		case nil:
		case func(selected []plan.Task, candidate plan.Task) bool:
			canRunTogether = v
		case map[string]float64:
			packageP75 = v
		}
	}
	return selectReadyDAGTasksWithScores(tasks, running, maxSlots, critDepth, fanOut, packageP75, canRunTogether)
}

// SelectReadyDAGTasksWithLPT accepts optional precomputed DAG scores, an overlap
// predicate, and historical package p75 durations in any order after maxSlots.
func SelectReadyDAGTasksWithLPT(
	tasks []plan.Task,
	running map[string]bool,
	maxSlots int,
	opts ...any,
) []int {
	var critDepth, fanOut map[string]int
	var canRunTogether func(selected []plan.Task, candidate plan.Task) bool
	var packageP75 map[string]float64
	intMapCount := 0
	for _, opt := range opts {
		switch v := opt.(type) {
		case nil:
		case func(selected []plan.Task, candidate plan.Task) bool:
			canRunTogether = v
		case map[string]float64:
			packageP75 = v
		case map[string]int:
			if intMapCount == 0 {
				critDepth = v
			} else {
				fanOut = v
			}
			intMapCount++
		}
	}
	if critDepth == nil || fanOut == nil {
		critDepth, fanOut = ComputeDAGPriorityScores(tasks)
	}
	return selectReadyDAGTasksWithScores(tasks, running, maxSlots, critDepth, fanOut, packageP75, canRunTogether)
}

// TaskHistoricalDuration returns the historical LPT duration estimate for t
// as the maximum package p75 duration among its writable file packages.
func TaskHistoricalDuration(t plan.Task, packageP75 map[string]float64) float64 {
	if len(packageP75) == 0 {
		return 0
	}
	best := 0.0
	for _, pkg := range telemetry.ExtractPackages(t.WritableFiles) {
		if d := packageP75[pkg]; d > best {
			best = d
		}
	}
	for _, wf := range t.WritableFiles {
		key := filepath.ToSlash(filepath.Clean(strings.TrimSpace(wf)))
		key = strings.TrimPrefix(key, "./")
		if d := packageP75[key]; d > best {
			best = d
		}
	}
	return best
}

func selectReadyDAGTasksWithScores(
	tasks []plan.Task,
	running map[string]bool,
	maxSlots int,
	critDepth map[string]int,
	fanOut map[string]int,
	packageP75 map[string]float64,
	canRunTogether func(selected []plan.Task, candidate plan.Task) bool,
) []int {
	if maxSlots <= 0 {
		return nil
	}
	statusByID := make(map[string]string, len(tasks))
	for _, t := range tasks {
		statusByID[t.ID] = t.Status
	}

	var candidates []int
	for i, t := range tasks {
		if running[t.ID] {
			continue
		}
		if t.Status != plan.StatusTodo && t.Status != plan.StatusIntegrateFailed {
			continue
		}
		ready := true
		for _, dep := range t.DependsOn {
			if statusByID[dep] != plan.StatusDone {
				ready = false
				break
			}
		}
		if ready {
			candidates = append(candidates, i)
		}
	}

	lptByID := make(map[string]float64, len(tasks))
	if len(packageP75) > 0 {
		for _, t := range tasks {
			lptByID[t.ID] = TaskHistoricalDuration(t, packageP75)
		}
	}

	sort.Slice(candidates, func(a, b int) bool {
		ta, tb := tasks[candidates[a]], tasks[candidates[b]]
		if critDepth[ta.ID] != critDepth[tb.ID] {
			return critDepth[ta.ID] > critDepth[tb.ID]
		}
		if lptByID[ta.ID] != lptByID[tb.ID] {
			return lptByID[ta.ID] > lptByID[tb.ID]
		}
		if fanOut[ta.ID] != fanOut[tb.ID] {
			return fanOut[ta.ID] > fanOut[tb.ID]
		}
		if ta.Wave != tb.Wave {
			return ta.Wave < tb.Wave
		}
		return ta.ID < tb.ID
	})

	runningTasks := make([]plan.Task, 0, len(tasks))
	for _, t := range tasks {
		if running[t.ID] {
			runningTasks = append(runningTasks, t)
		}
	}
	activeTasks := append([]plan.Task(nil), runningTasks...)

	var selected []int
	for _, idx := range candidates {
		if len(selected) >= maxSlots {
			break
		}
		cand := tasks[idx]
		if plan.OverlapsAnyTask(cand, runningTasks) {
			continue
		}
		if canRunTogether != nil && !canRunTogether(activeTasks, cand) {
			continue
		}
		selected = append(selected, idx)
		activeTasks = append(activeTasks, cand)
	}
	return selected
}

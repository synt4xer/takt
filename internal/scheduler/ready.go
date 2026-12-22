package scheduler

import (
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
)

// ReadyTaskInfo describes a task eligible for dispatch by an external orchestrator.
type ReadyTaskInfo struct {
	ID            string   `json:"id"`
	Wave          int      `json:"wave"`
	Status        string   `json:"status"`
	Title         string   `json:"title"`
	WritableFiles []string `json:"writable_files"`
	DependsOn     []string `json:"depends_on,omitempty"`
	Runner        string   `json:"runner,omitempty"`
	Model         string   `json:"model,omitempty"`
	Locked        bool     `json:"locked,omitempty"`
	PID           int      `json:"pid,omitempty"`
}

// ReadyReport summarizes which tasks can start concurrently without overlapping writable_files.
type ReadyReport struct {
	Ready   []ReadyTaskInfo `json:"ready"`
	Running []string        `json:"running"`
	Blocked []string        `json:"blocked"`
	Done    []string        `json:"done"`
}

// ComputeReadyTasks inspects plan dependencies and active task locks to return disjoint ready tasks.
func ComputeReadyTasks(repoRoot string, p *plan.Plan, maxSlots int) ReadyReport {
	report := ReadyReport{
		Ready:   []ReadyTaskInfo{},
		Running: []string{},
		Blocked: []string{},
		Done:    []string{},
	}
	if p == nil {
		return report
	}
	if maxSlots <= 0 {
		maxSlots = len(p.Tasks)
	}

	schedTasks := plan.SynthesizeWaveDependencies(p.Tasks)
	runningByID := make(map[string]bool)
	var runningTasks []plan.Task

	for _, t := range schedTasks {
		lockInfo := vcs.InspectTaskLock(repoRoot, t.ID)
		if lockInfo.Held || t.Status == plan.StatusInProgress {
			runningByID[t.ID] = true
			runningTasks = append(runningTasks, t)
			report.Running = append(report.Running, t.ID)
			continue
		}
		switch t.Status {
		case plan.StatusDone:
			report.Done = append(report.Done, t.ID)
		case plan.StatusBlocked:
			report.Blocked = append(report.Blocked, t.ID)
		}
	}

	critDepth, fanOut := ComputeDAGPriorityScores(schedTasks)
	packageP75 := loadHistoricalPackageDurations(repoRoot)
	indices := SelectReadyDAGTasksWithScores(schedTasks, runningByID, maxSlots, critDepth, fanOut, func(selected []plan.Task, cand plan.Task) bool {
		return !plan.OverlapsAnyTask(cand, runningTasks) && !plan.OverlapsAnyTask(cand, selected)
	}, packageP75)

	for _, idx := range indices {
		t := p.Tasks[idx]
		runner, model := plan.ResolveRunnerAndModelForAttempt(p, t, p.Runner, 1, false)
		report.Ready = append(report.Ready, ReadyTaskInfo{
			ID:            t.ID,
			Wave:          t.Wave,
			Status:        t.Status,
			Title:         t.Title,
			WritableFiles: append([]string(nil), t.WritableFiles...),
			DependsOn:     append([]string(nil), t.DependsOn...),
			Runner:        runner,
			Model:         model,
		})
	}
	return report
}

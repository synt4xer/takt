package plan

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/synt4xer/takt/internal/vcs"
)

// PatchTaskStatusWithLock performs a cross-process locked read-modify-write on a single task
// in planPath so concurrent single-task processes do not clobber each other's updates.
func PatchTaskStatusWithLock(planPath, repoRoot, taskID string, mutate func(t *Task)) error {
	if err := vcs.ValidateTaskID(taskID); err != nil {
		return err
	}
	if mutate == nil {
		return nil
	}
	return vcs.WithStateLock(repoRoot, vcs.DefaultStateLockTimeout, func() error {
		p, err := loadRawPlanFile(planPath)
		if err != nil {
			return err
		}
		found := false
		for i := range p.Tasks {
			if p.Tasks[i].ID == taskID {
				mutate(&p.Tasks[i])
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("task %q not found in %s", taskID, planPath)
		}
		return SavePlan(planPath, p)
	})
}

// ResetTaskInProgress resets only taskID from IN_PROGRESS to TODO under the state lock,
// leaving other concurrently running tasks untouched.
func ResetTaskInProgress(planPath, repoRoot, taskID string) error {
	return PatchTaskStatusWithLock(planPath, repoRoot, taskID, func(t *Task) {
		if t.Status == StatusInProgress {
			t.Status = StatusTodo
		}
	})
}

func loadRawPlanFile(planPath string) (*Plan, error) {
	data, err := os.ReadFile(planPath)
	if err != nil {
		return nil, fmt.Errorf("read plan %q: %w", planPath, err)
	}
	var p Plan
	switch ext := strings.ToLower(filepath.Ext(planPath)); ext {
	case ".yaml", ".yml":
		yamlPlan, err := parsePlanYAML(data)
		if err != nil {
			return nil, fmt.Errorf("parse plan %q: %w", planPath, err)
		}
		p = *yamlPlan
	default:
		normalized, err := normalizeJSONC(data)
		if err != nil {
			return nil, fmt.Errorf("parse plan %q: %w", planPath, err)
		}
		if err := json.Unmarshal(normalized, &p); err != nil {
			return nil, fmt.Errorf("parse plan %q: %w", planPath, err)
		}
	}
	return &p, nil
}

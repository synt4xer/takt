package ui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStatusTrackerAtomicWrite(t *testing.T) {
	tmp := t.TempDir()
	statusPath := filepath.Join(tmp, ".agents", "status.json")
	tasks := []TaskInit{
		{ID: "T1", Wave: 1, Status: "TODO", Thinking: "low"},
		{ID: "T2", Wave: 1, Status: "TODO", Thinking: "medium"},
	}

	if disabled := NewStatusTracker("", "feat/disabled", tasks, 3); disabled != nil {
		t.Fatalf("expected nil tracker when path is empty")
	}

	tracker := NewStatusTracker(statusPath, "feat/status-test", tasks, 3)
	if tracker == nil {
		t.Fatal("expected non-nil tracker")
	}

	var wg sync.WaitGroup
	for _, id := range []string{"T1", "T2"} {
		wg.Add(1)
		go func(taskID string) {
			defer wg.Done()
			tracker.MarkRunning(taskID, 1, "low")
			tracker.UpdateMilestone(taskID, "["+taskID+"] edit: main.go")
			tracker.MarkFinished(taskID, "DONE")
		}(id)
	}
	wg.Wait()

	raw, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatalf("read status.json: %v", err)
	}
	var live LiveStatus
	if err := json.Unmarshal(raw, &live); err != nil {
		t.Fatalf("unmarshal status.json: %v", err)
	}
	if live.FeatureBranch != "feat/status-test" || len(live.Tasks) != 2 {
		t.Fatalf("unexpected live status: %+v", live)
	}
	for _, lt := range live.Tasks {
		if lt.Status != "DONE" || lt.Attempt != 1 || !strings.Contains(lt.LastMilestone, "edit: main.go") {
			t.Fatalf("unexpected task live status for %s: %+v", lt.ID, lt)
		}
	}
}

func TestWatchStatusAndFormat(t *testing.T) {
	live := LiveStatus{
		FeatureBranch: "feat/watch-ui",
		StartedAt:     "2026-01-01T00:00:00Z",
		UpdatedAt:     "2026-01-01T00:01:00Z",
		Tasks: []TaskLiveStatus{
			{ID: "T1", Wave: 1, Status: "DONE", Attempt: 1, Thinking: "low", LastMilestone: "integrated"},
			{ID: "T2", Wave: 1, Status: "BLOCKED", Attempt: 3, Thinking: "high", LastMilestone: "test failed"},
		},
	}
	out := FormatLiveStatusTable(live)
	for _, want := range []string{"feat/watch-ui", "1/2 done (1 blocked)", "ID", "WAVE", "STATUS", "ATTEMPT", "THINKING", "MILESTONE", "T1", "integrated", "T2", "test failed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in formatted table:\n%s", want, out)
		}
	}

	tmp := t.TempDir()
	statusPath := filepath.Join(tmp, "status.json")
	data, err := json.Marshal(live)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statusPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := WatchStatus(ctx, statusPath, 50*time.Millisecond); err != nil {
		t.Fatalf("WatchStatus failed on terminal status: %v", err)
	}
}

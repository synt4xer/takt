package ui

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestMultiEventEmitterSequenceAndTailer(t *testing.T) {
	dir := t.TempDir()
	eventsPath := filepath.Join(dir, "runs", "r1", "events.jsonl")
	var buf bytes.Buffer

	em, err := NewMultiEventEmitter("r1", &buf, EventFormatJSON, eventsPath)
	if err != nil {
		t.Fatalf("NewMultiEventEmitter: %v", err)
	}
	em.Emit(ProgressEvent{Type: EventRunStarted, Status: "RUNNING", ActiveWorkers: 1})
	em.Emit(ProgressEvent{Type: EventTaskStarted, TaskID: "T1", Wave: 1})
	em.Emit(ProgressEvent{Type: EventTaskMilestone, TaskID: "T1", Milestone: "editing"})
	em.Emit(ProgressEvent{Type: EventTaskMilestone, TaskID: "T1", Milestone: "editing"})
	em.Emit(ProgressEvent{Type: EventTaskFinished, TaskID: "T1", Status: "DONE", CommitHash: "abc1234"})
	if err := em.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := em.LastSeq(); got != 4 {
		t.Fatalf("LastSeq = %d, want 4 (duplicate milestone skipped)", got)
	}
	events, last, err := ReadEvents(eventsPath, 0, "", 0)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if len(events) != 4 || last != 4 {
		t.Fatalf("ReadEvents got len=%d last=%d, want 4/4", len(events), last)
	}
	if events[0].RunID != "r1" || events[0].Seq != 1 {
		t.Fatalf("event[0] = %+v, want run_id=r1 seq=1", events[0])
	}
	if events[3].CommitHash != "abc1234" {
		t.Fatalf("event[3] commit_hash = %q, want abc1234", events[3].CommitHash)
	}

	filtered, _, err := ReadEvents(eventsPath, 1, "T1", 2)
	if err != nil {
		t.Fatalf("filtered ReadEvents: %v", err)
	}
	if len(filtered) != 2 || filtered[0].Seq != 2 || filtered[1].Seq != 3 {
		t.Fatalf("unexpected filtered events: %+v", filtered)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var seen []uint64
	cursor, err := FollowEvents(ctx, eventsPath, 2, "", 10*time.Millisecond, func(ev ProgressEvent) error {
		seen = append(seen, ev.Seq)
		return nil
	})
	if err != nil {
		t.Fatalf("FollowEvents: %v", err)
	}
	if cursor != 4 || len(seen) != 2 || seen[0] != 3 || seen[1] != 4 {
		t.Fatalf("FollowEvents cursor=%d seen=%v, want 4 / [3 4]", cursor, seen)
	}
}

func TestPerRunTaskStateAggregation(t *testing.T) {
	runDir := filepath.Join(t.TempDir(), "runs", "smoke-1")
	tasksDir := filepath.Join(runDir, "tasks")

	em, err := NewMultiEventEmitter("smoke-1", nil, EventFormatText, filepath.Join(runDir, "events.jsonl"))
	if err != nil {
		t.Fatalf("NewMultiEventEmitter: %v", err)
	}
	defer em.Close()

	st1 := NewStatusTrackerWithEvents("", "feat/x", []TaskInit{{ID: "T1", Wave: 1, Status: "TODO"}}, 3, em)
	st1.SetRunMeta("smoke-1", "single_task", tasksDir)
	st1.MarkRunningWithMeta("T1", 1, "low", "claude", "sonnet")
	st1.MarkFinishedWithDetail("T1", "DONE", "deadbee", "", "")
	st1.Close()

	st2 := NewStatusTrackerWithEvents("", "feat/x", []TaskInit{{ID: "T2", Wave: 1, Status: "TODO"}}, 3, em)
	st2.SetRunMeta("smoke-1", "single_task", tasksDir)
	st2.MarkRunningWithMeta("T2", 1, "medium", "codex", "gpt-5")
	st2.Close()

	agg, err := AggregateRunStatus(runDir, "feat/x")
	if err != nil {
		t.Fatalf("AggregateRunStatus: %v", err)
	}
	if agg.RunID != "smoke-1" || agg.ActiveWorkers != 1 || agg.State != "running" || len(agg.Tasks) != 2 {
		t.Fatalf("unexpected aggregated status: %+v", agg)
	}
	if agg.Tasks[0].ID != "T1" || agg.Tasks[0].CommitHash != "deadbee" || agg.Tasks[0].Runner != "claude" {
		t.Fatalf("unexpected T1: %+v", agg.Tasks[0])
	}
	if agg.Tasks[1].ID != "T2" || agg.Tasks[1].Status != "IN_PROGRESS" || agg.Tasks[1].Model != "gpt-5" {
		t.Fatalf("unexpected T2: %+v", agg.Tasks[1])
	}
}

func TestMultiEventEmitterSharedFileMonotonicSeq(t *testing.T) {
	eventsPath := filepath.Join(t.TempDir(), "runs", "shared", "events.jsonl")
	em1, err := NewMultiEventEmitter("shared", nil, EventFormatText, eventsPath)
	if err != nil {
		t.Fatalf("NewMultiEventEmitter em1: %v", err)
	}
	defer em1.Close()

	em2, err := NewMultiEventEmitter("shared", nil, EventFormatText, eventsPath)
	if err != nil {
		t.Fatalf("NewMultiEventEmitter em2: %v", err)
	}
	defer em2.Close()

	em1.Emit(ProgressEvent{Type: EventTaskStarted, TaskID: "T1", Wave: 1})
	em2.Emit(ProgressEvent{Type: EventTaskStarted, TaskID: "T2", Wave: 1})
	em1.Emit(ProgressEvent{Type: EventTaskFinished, TaskID: "T1", Status: "DONE"})
	em2.Emit(ProgressEvent{Type: EventTaskFinished, TaskID: "T2", Status: "DONE"})

	events, last, err := ReadEvents(eventsPath, 0, "", 0)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if len(events) != 4 || last != 4 {
		t.Fatalf("ReadEvents len=%d last=%d, want 4/4", len(events), last)
	}
	for i, ev := range events {
		want := uint64(i + 1)
		if ev.Seq != want {
			t.Fatalf("events[%d].Seq = %d, want %d (all=%+v)", i, ev.Seq, want, events)
		}
	}
}

func TestAggregateRunStatusGatePassedAndIntegrateFailed(t *testing.T) {
	t.Run("all gate passed", func(t *testing.T) {
		runDir := filepath.Join(t.TempDir(), "runs", "gp")
		tasksDir := filepath.Join(runDir, "tasks")
		em, err := NewMultiEventEmitter("gp", nil, EventFormatText, filepath.Join(runDir, "events.jsonl"))
		if err != nil {
			t.Fatalf("NewMultiEventEmitter: %v", err)
		}
		defer em.Close()
		st := NewStatusTrackerWithEvents("", "feat/x", []TaskInit{{ID: "T1", Wave: 1, Status: "TODO"}}, 1, em)
		st.SetRunMeta("gp", "single_task", tasksDir)
		st.MarkRunningWithMeta("T1", 1, "low", "claude", "sonnet")
		st.MarkFinishedWithDetail("T1", "GATE_PASSED", "abc1234", "", "")
		st.Close()

		agg, err := AggregateRunStatus(runDir, "feat/x")
		if err != nil {
			t.Fatalf("AggregateRunStatus: %v", err)
		}
		if agg.State != "gate_passed" {
			t.Fatalf("State = %q, want gate_passed", agg.State)
		}
	})

	t.Run("integrate failed", func(t *testing.T) {
		runDir := filepath.Join(t.TempDir(), "runs", "if")
		tasksDir := filepath.Join(runDir, "tasks")
		em, err := NewMultiEventEmitter("if", nil, EventFormatText, filepath.Join(runDir, "events.jsonl"))
		if err != nil {
			t.Fatalf("NewMultiEventEmitter: %v", err)
		}
		defer em.Close()
		st := NewStatusTrackerWithEvents("", "feat/x", []TaskInit{{ID: "T1", Wave: 1, Status: "TODO"}}, 1, em)
		st.SetRunMeta("if", "single_task", tasksDir)
		st.MarkRunningWithMeta("T1", 1, "low", "claude", "sonnet")
		st.MarkFinishedWithDetail("T1", "INTEGRATE_FAILED", "", "merge conflict", "")
		st.Close()

		agg, err := AggregateRunStatus(runDir, "feat/x")
		if err != nil {
			t.Fatalf("AggregateRunStatus: %v", err)
		}
		if agg.State != "integrate_failed" {
			t.Fatalf("State = %q, want integrate_failed", agg.State)
		}
	})
}

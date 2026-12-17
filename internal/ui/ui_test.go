package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/synt4xer/takt/internal/worker"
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

func TestEventEmitterAndTrackerStreaming(t *testing.T) {
	if err := ValidateEventFormat("text"); err != nil {
		t.Fatalf("unexpected error for text: %v", err)
	}
	if err := ValidateEventFormat("JSON"); err != nil {
		t.Fatalf("unexpected error for JSON: %v", err)
	}
	if err := ValidateEventFormat("xml"); err == nil {
		t.Fatal("expected error for unsupported format")
	}

	if got := FormatMilestoneLine("T1", "edit: main.go"); got != "[T1] edit: main.go" {
		t.Fatalf("unexpected formatted line: %q", got)
	}
	if got := FormatMilestoneLine("T1", "[T1] edit: main.go"); got != "[T1] edit: main.go" {
		t.Fatalf("expected no duplicate prefix, got: %q", got)
	}

	var buf bytes.Buffer
	if NewEventEmitter(&buf, "text") != nil {
		t.Fatal("expected nil emitter for text format")
	}
	emitter := NewEventEmitter(&buf, "json")
	if emitter == nil {
		t.Fatal("expected non-nil json emitter")
	}

	tasks := []TaskInit{
		{ID: "T1", Wave: 1, Status: "TODO", Thinking: "low"},
		{ID: "T2", Wave: 1, Status: "TODO", Thinking: "medium"},
	}
	tracker := NewStatusTrackerWithEvents("", "feat/events", tasks, 3, emitter)
	if tracker == nil {
		t.Fatal("expected non-nil tracker when emitter is set even with empty statusPath")
	}

	var wg sync.WaitGroup
	for _, id := range []string{"T1", "T2"} {
		wg.Add(1)
		go func(taskID string) {
			defer wg.Done()
			tracker.MarkStarted(taskID, 1)
			tracker.MarkRunning(taskID, 1, "low")
			tracker.UpdateMilestone(taskID, "edit: a.go")
			tracker.UpdateMilestone(taskID, "edit: a.go") // duplicate should be suppressed
			tracker.UpdateMilestone(taskID, "test: go test")
			tracker.MarkFinished(taskID, "DONE")
		}(id)
	}
	wg.Wait()

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	// Expected per task: task_started, task_attempt, 2 unique task_milestone, task_finished = 5 * 2 = 10
	if len(lines) != 10 {
		t.Fatalf("expected 10 deduplicated NDJSON lines, got %d:\n%s", len(lines), buf.String())
	}
	counts := make(map[string]int)
	for _, line := range lines {
		var ev ProgressEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		counts[ev.Type]++
	}
	if counts["task_started"] != 2 || counts["task_attempt"] != 2 || counts["task_milestone"] != 4 || counts["task_finished"] != 2 {
		t.Fatalf("unexpected event counts: %+v", counts)
	}
}

func TestPhaseStreamingAndBottleneckFormatting(t *testing.T) {
	statusPath := filepath.Join(t.TempDir(), "status.json")
	var buf bytes.Buffer
	emitter := NewEventEmitter(&buf, "json")
	tracker := NewStatusTrackerWithEvents(statusPath, "feat/phase-ui", []TaskInit{
		{ID: "T1", Wave: 1, Status: "TODO", Thinking: "medium"},
	}, 3, emitter)

	tracker.MarkStarted("T1", 1)
	tracker.UpdatePhase("T1", "worktree_setup")
	tracker.RecordPhaseDuration("T1", "worktree_setup", 1.0)
	tracker.MarkRunning("T1", 1, "medium")
	tracker.UpdatePhase("T1", "worker") // same as MarkRunning initial phase; should not duplicate task_phase
	tracker.RecordPhaseDuration("T1", "worker", 7.0)
	tracker.UpdatePhase("T1", "gate")
	tracker.RecordPhaseDuration("T1", "gate", 2.0)
	tracker.MarkFinished("T1", "DONE")

	data, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatalf("read status.json: %v", err)
	}
	var live LiveStatus
	if err := json.Unmarshal(data, &live); err != nil {
		t.Fatalf("unmarshal status.json: %v", err)
	}
	if live.Bottleneck != "worker (70%)" {
		t.Fatalf("expected bottleneck 'worker (70%%)', got %q", live.Bottleneck)
	}
	table := FormatLiveStatusTable(live)
	if !strings.Contains(table, "PHASE") || !strings.Contains(table, "ELAPSED") || !strings.Contains(table, "Bottleneck: worker (70%)") {
		t.Fatalf("unexpected formatted table:\n%s", table)
	}

	var phaseEvents []string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var ev ProgressEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid NDJSON: %v", err)
		}
		if ev.Type == "task_phase" {
			phaseEvents = append(phaseEvents, ev.Phase)
		}
	}
	if len(phaseEvents) != 2 || phaseEvents[0] != "worktree_setup" || phaseEvents[1] != "gate" {
		t.Fatalf("expected [worktree_setup gate] task_phase events, got %v", phaseEvents)
	}
}

func TestReadLastLogLine(t *testing.T) {
	tmp := t.TempDir()
	emptyPath := filepath.Join(tmp, "empty.log")
	if err := os.WriteFile(emptyPath, []byte("\n   \n\t\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	multiPath := filepath.Join(tmp, "multi.log")
	if err := os.WriteFile(multiPath, []byte("first line\n  second line  \n\n   \n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		path string
		want string
	}{
		{name: "missing file", path: filepath.Join(tmp, "missing.log"), want: ""},
		{name: "whitespace only", path: emptyPath, want: ""},
		{name: "last non-empty trimmed", path: multiPath, want: "second line"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReadLastLogLine(tc.path); got != tc.want {
				t.Fatalf("ReadLastLogLine(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

func TestReadLastLogLinesTailSeek(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "large.log")
	var sb strings.Builder
	sb.WriteString("head-marker\n")
	for i := 0; i < 2000; i++ {
		sb.WriteString("filler line to exceed the tail window\n")
	}
	sb.WriteString("alpha\nalpha\nbeta\n\n gamma \n")
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := ReadLastLogLines(path, 0); got != nil {
		t.Fatalf("expected nil for n<=0, got %v", got)
	}
	if got := ReadLastLogLines(filepath.Join(tmp, "missing.log"), 2); got != nil {
		t.Fatalf("expected nil for missing file, got %v", got)
	}

	got := ReadLastLogLines(path, 3)
	want := []string{"alpha", "beta", "gamma"}
	if len(got) != len(want) {
		t.Fatalf("ReadLastLogLines = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ReadLastLogLines = %v, want %v", got, want)
		}
	}
	if strings.Contains(strings.Join(got, "\n"), "head-marker") {
		t.Fatalf("tail read unexpectedly included file head: %v", got)
	}
}

func TestStatusTrackerUpdateUsageAndDebounce(t *testing.T) {
	statusPath := filepath.Join(t.TempDir(), ".agents", "status.json")
	tracker := NewStatusTracker(statusPath, "feat/usage", []TaskInit{{"T1", 1, "TODO", 0, "low"}}, 3)
	t.Cleanup(tracker.Close)

	tracker.MarkRunning("T1", 1, "low")
	tracker.UpdateMilestone("T1", "edit: a.go")
	tracker.UpdateUsage("T1", &worker.UsageMetrics{Input: 50, CacheRead: 50, Output: 20})

	// Debounced updates are not flushed immediately.
	raw, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	var before LiveStatus
	if err := json.Unmarshal(raw, &before); err != nil {
		t.Fatal(err)
	}
	if before.Tasks[0].LastMilestone == "edit: a.go" || before.Tasks[0].Usage != nil {
		t.Fatalf("expected coalesced update not yet on disk, got %+v", before.Tasks[0])
	}

	// After the debounce window the latest state is flushed once.
	time.Sleep(statusFlushDebounce + 200*time.Millisecond)
	raw, err = os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	var after LiveStatus
	if err := json.Unmarshal(raw, &after); err != nil {
		t.Fatal(err)
	}
	if after.Tasks[0].LastMilestone != "edit: a.go" {
		t.Fatalf("expected milestone after debounce, got %+v", after.Tasks[0])
	}
	if after.Tasks[0].Usage == nil || after.Tasks[0].Usage.Input != 50 || after.Tasks[0].Usage.CacheRead != 50 || after.Tasks[0].Usage.Output != 20 {
		t.Fatalf("unexpected usage after debounce: %+v", after.Tasks[0].Usage)
	}
	if got := after.Tasks[0].Usage.CacheHitPct(); got != 50 {
		t.Fatalf("expected 50%% cache hit, got %v", got)
	}

	// Close flushes pending dirty state without waiting for the debounce timer.
	tracker.UpdateMilestone("T1", "test: go test")
	tracker.Close()
	raw, err = os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	var closed LiveStatus
	if err := json.Unmarshal(raw, &closed); err != nil {
		t.Fatal(err)
	}
	if closed.Tasks[0].LastMilestone != "test: go test" {
		t.Fatalf("expected Close to flush pending milestone, got %+v", closed.Tasks[0])
	}
}

func TestLiveProgressRendererPlainAndTTY(t *testing.T) {
	// Plain: non-TTY and plain=true both emit plain lines without ANSI.
	for _, tc := range []struct {
		name       string
		tty, plain bool
	}{
		{"non-tty", false, false},
		{"plain overrides tty", true, true},
	} {
		var buf bytes.Buffer
		r := NewLiveProgressRenderer(&buf, tc.tty, tc.plain)
		if r.IsANSI() {
			t.Fatalf("%s: expected non-ANSI", tc.name)
		}
		r.SetTask("T1", "[T1] running")
		r.SetTask("T2", "[T2] running")
		r.Render("[T1] done")
		r.Close()
		r.SetTask("T1", "after close") // no-op
		out := buf.String()
		if strings.Contains(out, "\x1b[") {
			t.Fatalf("%s: unexpected ANSI in %q", tc.name, out)
		}
		for _, want := range []string{"[T1] running", "[T2] running", "[T1] done"} {
			if !strings.Contains(out, want) {
				t.Fatalf("%s: missing %q in %q", tc.name, want, out)
			}
		}
		if strings.Contains(out, "after close") {
			t.Fatalf("%s: write after close leaked", tc.name)
		}
	}
	// TTY: ANSI in-place updates, cursor-up on redraw, Close idempotent.
	var buf bytes.Buffer
	r := NewLiveProgressRenderer(&buf, true, false)
	if !r.IsANSI() {
		t.Fatal("expected ANSI mode")
	}
	r.SetTask("T1", "[T1] running")
	r.SetTask("T2", "[T2] running")
	r.SetTask("T1", "[T1] done")
	r.SetTask("T2", "") // shrink block, clears leftover line
	r.Close()
	r.Close()
	out := buf.String()
	if !strings.Contains(out, "\x1b[") {
		t.Fatalf("expected ANSI escapes in %q", out)
	}
	if !strings.Contains(out, "\x1b[2K") {
		t.Fatalf("expected clear-line in %q", out)
	}
	if !strings.Contains(out, "[T1] done") {
		t.Fatalf("missing updated line in %q", out)
	}
	// Concurrent use must be race-free (run with -race in CI).
	var buf2 bytes.Buffer
	r2 := NewLiveProgressRenderer(&buf2, true, false)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			id := string(rune('A' + n))
			for j := 0; j < 20; j++ {
				r2.SetTask(id, "line")
				r2.Flush()
			}
		}(i)
	}
	wg.Wait()
	r2.Close()
	if !strings.Contains(buf2.String(), "\x1b[") {
		t.Fatal("expected ANSI in concurrent render")
	}
}

func BenchmarkReadLastLogLine(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench.log")
	var sb strings.Builder
	for i := 0; i < 5000; i++ {
		sb.WriteString("log line from a worker run for tail seek benchmarking\n")
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ReadLastLogLine(path)
	}
}

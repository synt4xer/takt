package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRateLimiter_AcquireReleaseAndCooldown(t *testing.T) {
	rl := NewRateLimiter(2)
	rl.AcquireSlot()
	rl.AcquireSlot()
	rl.ReleaseSlot()
	rl.ReleaseSlot()

	// No cooldown active: returns immediately
	rl.WaitIfCoolingDown()

	// Short cooldown test
	rl.mu.Lock()
	rl.cooldownUntil = time.Now().Add(15 * time.Millisecond)
	rl.mu.Unlock()
	start := time.Now()
	rl.WaitIfCoolingDown()
	if time.Since(start) < 10*time.Millisecond {
		t.Fatalf("expected WaitIfCoolingDown to block briefly")
	}

	_ = rl.RecordRateLimit()
	if rl.ActiveLimit() != 1 {
		t.Fatalf("expected ActiveLimit halved to 1, got %d", rl.ActiveLimit())
	}
	rl.RecordSuccess()
}

func TestUsageMetricsSummary_TableDriven(t *testing.T) {
	cases := []struct {
		name string
		u    UsageMetrics
		want string
	}{
		{"zero", UsageMetrics{}, ""},
		{"with data", UsageMetrics{Input: 100, Output: 50, CacheRead: 100}, "in=100 out=50 cache=50%"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.u.Summary(); got != tc.want {
				t.Errorf("Summary() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestToolLoopDetector_ObserveToolResult(t *testing.T) {
	d := &ToolLoopDetector{}
	if err := d.ObserveToolResult("bash", "go test", true); err != nil {
		t.Fatalf("unexpected err 1: %v", err)
	}
	if err := d.ObserveToolResult("bash", "go test", false); err != nil {
		t.Fatalf("unexpected err on reset: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := d.ObserveToolResult("read", "foo.go", true); err != nil {
			t.Fatalf("unexpected err before threshold: %v", err)
		}
	}
	if err := d.ObserveToolResult("read", "foo.go", true); err == nil || !strings.Contains(err.Error(), "loop detected") {
		t.Fatalf("expected loop detected on 3rd identical failure, got %v", err)
	}
}

func TestExtractNeedFileRequest_TableDriven(t *testing.T) {
	cases := []struct {
		name string
		line string
		want string
	}{
		{"empty", "   ", ""},
		{"plain text", "NEED_FILE: internal/plan/plan.go", "NEED_FILE: internal/plan/plan.go"},
		{"invalid json", "{bad", ""},
		{"jsonl blocks", `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"NEED_FILE: a.go"}]}}`, "NEED_FILE: a.go"},
		{"jsonl plain string", `{"type":"message_end","message":{"role":"assistant","content":"NEED_FILE: b.go"}}`, "NEED_FILE: b.go"},
		{"non-assistant ignored", `{"type":"message_end","message":{"role":"user","content":"NEED_FILE: c.go"}}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractNeedFileRequest([]byte(tc.line)); got != tc.want {
				t.Errorf("ExtractNeedFileRequest = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClassifyFailureReason_TableDriven(t *testing.T) {
	cases := []struct {
		err  string
		want string
	}{
		{"", ""},
		{"context deadline exceeded", "timeout"},
		{"out-of-scope file modified", "out-of-scope"},
		{"loop detected: 3 consecutive", "loop"},
		{"undefined: FooBar", "compile"},
		{"targeted_check failed", "test"},
		{"unexpected gate rejection", "gate"},
	}
	for _, tc := range cases {
		if got := ClassifyFailureReason(tc.err); got != tc.want {
			t.Errorf("ClassifyFailureReason(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestSummarizeToolArgs_TableDriven(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "", ""},
		{"invalid json", "{", ""},
		{"command", `{"command":"go test ./..."}`, "go test ./..."},
		{"path", `{"path":"cmd/main.go"}`, "cmd/main.go"},
		{"paths slice", `{"paths":["a.go","b.go"]}`, "a.go, b.go"},
		{"none matching", `{"other":123}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SummarizeToolArgs(json.RawMessage(tc.raw)); got != tc.want {
				t.Errorf("SummarizeToolArgs(%s) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestRotateLogIfNeeded_TableDriven(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "worker.log")

	if err := RotateLogIfNeeded(logPath, 0); err != nil {
		t.Fatalf("maxBytes<=0 should be nil: %v", err)
	}
	if err := RotateLogIfNeeded(logPath, 100); err != nil {
		t.Fatalf("missing file should be nil: %v", err)
	}
	if err := os.WriteFile(logPath, []byte("small"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RotateLogIfNeeded(logPath, 100); err != nil {
		t.Fatalf("small file should be nil: %v", err)
	}
	if err := os.WriteFile(logPath, []byte(strings.Repeat("x", 150)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RotateLogIfNeeded(logPath, 100); err != nil {
		t.Fatalf("rotate failed: %v", err)
	}
	if _, err := os.Stat(logPath + ".1"); err != nil {
		t.Fatalf("expected rotated file %s.1: %v", logPath, err)
	}
}

func TestEventExtractors_TableDriven(t *testing.T) {
	t.Run("ExtractMilestoneFromEvent", func(t *testing.T) {
		cases := []struct {
			ev   map[string]any
			want string
		}{
			{map[string]any{"type": "tool_execution_start", "toolName": "bash"}, "tool:bash"},
			{map[string]any{"type": "tool_execution_start", "tool": "read"}, "tool:read"},
			{map[string]any{"type": "tool_call", "name": "edit"}, "tool:edit"},
			{map[string]any{"type": "turn_start"}, "thinking"},
			{map[string]any{"type": "message_start"}, "responding"},
			{map[string]any{"type": "other"}, ""},
		}
		for _, tc := range cases {
			if got := ExtractMilestoneFromEvent(tc.ev); got != tc.want {
				t.Errorf("ExtractMilestoneFromEvent(%v) = %q, want %q", tc.ev, got, tc.want)
			}
		}
	})

	t.Run("ExtractUsageFromEvent", func(t *testing.T) {
		u, ok := ExtractUsageFromEvent(map[string]any{
			"usage": map[string]any{"input": float64(10), "output_tokens": int64(5), "cacheRead": int(3), "cache_write": float64(1)},
		})
		if !ok || u.Input != 10 || u.Output != 5 || u.CacheRead != 3 || u.CacheWrite != 1 {
			t.Fatalf("unexpected usage: %+v ok=%v", u, ok)
		}
		u2, ok2 := ExtractUsageFromEvent(map[string]any{
			"message": map[string]any{"usage": map[string]any{"input_tokens": float64(7)}},
		})
		if !ok2 || u2.Input != 7 {
			t.Fatalf("unexpected nested usage: %+v ok=%v", u2, ok2)
		}
		if _, ok3 := ExtractUsageFromEvent(map[string]any{"type": "noop"}); ok3 {
			t.Fatal("expected ok=false when no usage present")
		}
	})

	t.Run("ExtractAssistantTextFromEvent", func(t *testing.T) {
		got := ExtractAssistantTextFromEvent(map[string]any{
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": "hello "},
					map[string]any{"type": "tool", "text": "ignored"},
					map[string]any{"type": "text", "text": "world"},
				},
			},
		})
		if got != "hello world" {
			t.Fatalf("got %q, want %q", got, "hello world")
		}
		if got := ExtractAssistantTextFromEvent(map[string]any{"message": map[string]any{"role": "user"}}); got != "" {
			t.Fatalf("expected empty for non-assistant, got %q", got)
		}
	})

	t.Run("extractStringFromAny and extractTextFromAny and parseGenericJSONLine", func(t *testing.T) {
		if got := extractStringFromAny(map[string]any{"message": " boom "}); got != "boom" {
			t.Fatalf("extractStringFromAny = %q", got)
		}
		if got := extractTextFromAny([]any{map[string]any{"type": "text", "text": "hi"}}); got != "hi" {
			t.Fatalf("extractTextFromAny = %q", got)
		}
		var u UsageMetrics
		txt, ms, merr := parseGenericJSONLine([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}`), &u)
		if txt != "done" || ms != "" || merr != "" {
			t.Fatalf("parseGenericJSONLine = (%q, %q, %q)", txt, ms, merr)
		}
	})
}

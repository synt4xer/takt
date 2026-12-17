package worker

import (
	"testing"
)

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

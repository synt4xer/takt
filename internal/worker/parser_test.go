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

func TestParseStructuredJSONLinePrecompiledPathsAndKeepaliveShortCircuit(t *testing.T) {
	spec := &OutputParserSpec{
		TextPaths:  []string{"payload.msg"},
		ToolPaths:  []string{"payload.op"},
		FilePaths:  []string{"payload.target"},
		ErrorPaths: []string{"payload.err.detail"},
		UsagePath:  "stats.tokens",
	}
	compiled := compiledOutputParserFor(spec)
	if again := compiledOutputParserFor(spec); again != compiled {
		t.Fatal("expected compiled parser to be cached for spec pointer")
	}
	if len(compiled.textPaths) != 1 || len(compiled.textPaths[0]) != 2 || compiled.textPaths[0][0] != "payload" || compiled.textPaths[0][1] != "msg" {
		t.Fatalf("unexpected compiled text paths: %#v", compiled.textPaths)
	}
	if len(compiled.usagePaths) != 3 || len(compiled.usagePaths[0]) != 2 {
		t.Fatalf("unexpected compiled usage paths: %#v", compiled.usagePaths)
	}

	var usage UsageMetrics
	ev := ParseStructuredJSONLine([]byte(`{"payload":{"op":"write_file","target":"pkg/app.go","msg":"done","err":{"detail":"warn"}},"stats":{"tokens":{"input":9,"output":3}}}`), spec, &usage)
	if ev.Text != "done" || ev.ToolName != "write_file" || ev.FilePath != "pkg/app.go" || ev.ModelErr != "warn" {
		t.Fatalf("unexpected parsed event: %+v", ev)
	}
	if usage.Input != 9 || usage.Output != 3 {
		t.Fatalf("unexpected usage: %+v", usage)
	}

	zero := ParseStructuredJSONLine([]byte(`{"type":"ping"}`), spec, &usage)
	if zero != (ParsedOutputEvent{}) {
		t.Fatalf("expected ping keepalive to be ignored, got %+v", zero)
	}
	zero = ParseStructuredJSONLine([]byte(` { "type" : "keepalive", "ts" : 1 } `), spec, &usage)
	if zero != (ParsedOutputEvent{}) {
		t.Fatalf("expected keepalive to be ignored, got %+v", zero)
	}
	zero = ParseStructuredJSONLine([]byte(`plain text line without braces`), spec, &usage)
	if zero != (ParsedOutputEvent{}) {
		t.Fatalf("expected non-JSON line to be ignored, got %+v", zero)
	}
}

func BenchmarkParseStructuredJSONLine(b *testing.B) {
	spec := newStructuredParser("message.usage")
	line := []byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"hello world"}],"usage":{"input_tokens":120,"output_tokens":45,"cache_read_input_tokens":80}}}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var usage UsageMetrics
		_ = ParseStructuredJSONLine(line, spec, &usage)
	}
}

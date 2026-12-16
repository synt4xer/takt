package worker

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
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

func TestBuiltinStructuredPresetsParseAndAuditArgs(t *testing.T) {
	specs := DefaultRunnerSpecs()
	cases := []struct {
		name       string
		textLine   string
		toolLine   string
		errorLine  string
		wantTool   string
		wantFile   string
		wantInput  int64
		wantOutput int64
		wantAudit  []string
	}{
		{
			name:       "opencode",
			textLine:   `{"type":"step_finish","part":{"type":"text","text":"opencode done","tokens":{"input":11,"output":3}}}`,
			toolLine:   `{"type":"tool_use","part":{"type":"tool","tool":"read","state":{"input":{"file_path":"main.go"}}}}`,
			errorLine:  `{"type":"tool_use","part":{"tool":"read","state":{"input":{"file_path":"main.go"}}},"error":{"message":"read failed"}}`,
			wantTool:   "read",
			wantFile:   "main.go",
			wantInput:  11,
			wantOutput: 3,
			wantAudit:  []string{"run", "--format", "json", "--agent", "plan", "--model", "m1", "audit diff"},
		},
		{
			name:       "commandcode",
			textLine:   `{"type":"assistant","message":{"content":[{"type":"text","text":"commandcode done"}],"usage":{"input_tokens":12,"output_tokens":4}}}`,
			toolLine:   `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"main.go"}}]}}`,
			errorLine:  `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"main.go"}}]},"error":{"message":"edit failed"}}`,
			wantTool:   "Edit",
			wantFile:   "main.go",
			wantInput:  12,
			wantOutput: 4,
			wantAudit:  []string{"-p", "audit diff", "--skip-onboarding", "--output-format", "json", "--plan", "--model", "m1"},
		},
		{
			name:       "kiro",
			textLine:   `{"type":"assistant","content":"kiro done","usage":{"input":13,"output":5}}`,
			toolLine:   `{"type":"tool_use","tool":"write","path":"main.go"}`,
			errorLine:  `{"type":"tool_use","tool":"write","path":"main.go","error":"write failed"}`,
			wantTool:   "write",
			wantFile:   "main.go",
			wantInput:  13,
			wantOutput: 5,
			wantAudit:  []string{"chat", "--no-interactive", "--v3", "--output-format", "stream-json", "--trust-tools=", "audit diff"},
		},
		{
			name:       "kilo",
			textLine:   `{"type":"step_finish","part":{"type":"text","text":"kilo done","tokens":{"input":14,"output":6}}}`,
			toolLine:   `{"type":"tool_use","part":{"type":"tool","tool":"read","state":{"input":{"filePath":"main.go"}}}}`,
			errorLine:  `{"type":"tool_use","part":{"tool":"read","state":{"input":{"filePath":"main.go"}}},"error":{"message":"read failed"}}`,
			wantTool:   "read",
			wantFile:   "main.go",
			wantInput:  14,
			wantOutput: 6,
			wantAudit:  []string{"run", "--format", "json", "--agent", "ask", "--model", "m1", "audit diff"},
		},
		{
			name:       "kilocode",
			textLine:   `{"type":"step_finish","part":{"type":"text","text":"kilocode done","tokens":{"input":15,"output":7}}}`,
			toolLine:   `{"type":"tool_use","part":{"type":"tool","tool":"read","state":{"input":{"file_path":"main.go"}}}}`,
			errorLine:  `{"type":"tool_use","part":{"tool":"read","state":{"input":{"file_path":"main.go"}}},"error":{"message":"read failed"}}`,
			wantTool:   "read",
			wantFile:   "main.go",
			wantInput:  15,
			wantOutput: 7,
			wantAudit:  []string{"run", "--format", "json", "--agent", "ask", "--model", "m1", "audit diff"},
		},
		{
			name:       "cursor",
			textLine:   `{"type":"assistant","message":{"content":[{"type":"text","text":"cursor done"}],"usage":{"input_tokens":16,"output_tokens":8}}}`,
			toolLine:   `{"type":"tool_call","tool":"edit","file_path":"main.go"}`,
			errorLine:  `{"type":"tool_call","tool":"edit","file_path":"main.go","error":{"message":"edit failed"}}`,
			wantTool:   "edit",
			wantFile:   "main.go",
			wantInput:  16,
			wantOutput: 8,
			wantAudit:  []string{"-p", "--trust", "--mode=ask", "--output-format", "stream-json", "--model", "m1", "audit diff"},
		},
		{
			name:       "claude",
			textLine:   `{"type":"assistant","message":{"content":[{"type":"text","text":"claude done"}],"usage":{"input_tokens":17,"output_tokens":9}}}`,
			toolLine:   `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"main.go"}}]}}`,
			errorLine:  `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"main.go"}}]},"error":{"message":"edit failed"}}`,
			wantTool:   "Edit",
			wantFile:   "main.go",
			wantInput:  17,
			wantOutput: 9,
			wantAudit:  []string{"-p", "audit diff", "--output-format", "stream-json", "--verbose", "--permission-mode", "plan", "--model", "m1"},
		},
		{
			name:       "codex",
			textLine:   `{"type":"item.completed","item":{"type":"agent_message","text":"codex done"},"usage":{"input_tokens":18,"output_tokens":10}}`,
			toolLine:   `{"type":"item.completed","item":{"type":"tool_call","tool":"edit","path":"main.go"}}`,
			errorLine:  `{"type":"item.completed","item":{"type":"tool_call","tool":"edit","path":"main.go"},"error":{"message":"edit failed"}}`,
			wantTool:   "edit",
			wantFile:   "main.go",
			wantInput:  18,
			wantOutput: 10,
			wantAudit:  []string{"exec", "--json", "--sandbox", "read-only", "audit diff", "--model", "m1"},
		},
		{
			name:       "copilot",
			textLine:   `{"type":"assistant","data":{"content":"copilot done"},"usage":{"input_tokens":19,"output_tokens":11}}`,
			toolLine:   `{"type":"tool_use","data":{"tool":"edit","file_path":"main.go"}}`,
			errorLine:  `{"type":"tool_use","data":{"tool":"edit","file_path":"main.go","error":"edit failed"}}`,
			wantTool:   "edit",
			wantFile:   "main.go",
			wantInput:  19,
			wantOutput: 11,
			wantAudit:  []string{"-p", "audit diff", "--output-format", "json", "--allow-tool=read", "--deny-tool=write", "--deny-tool=shell", "--model", "m1"},
		},
		{
			name:       "github-copilot",
			textLine:   `{"type":"assistant","data":{"content":"github-copilot done"},"usage":{"input_tokens":20,"output_tokens":12}}`,
			toolLine:   `{"type":"tool_use","data":{"tool":"edit","file_path":"main.go"}}`,
			errorLine:  `{"type":"tool_use","data":{"tool":"edit","file_path":"main.go","error":"edit failed"}}`,
			wantTool:   "edit",
			wantFile:   "main.go",
			wantInput:  20,
			wantOutput: 12,
			wantAudit:  []string{"-p", "audit diff", "--output-format", "json", "--allow-tool=read", "--deny-tool=write", "--deny-tool=shell", "--model", "m1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/structured_output_and_audit_args", func(t *testing.T) {
			spec, ok := specs[tc.name]
			if !ok {
				t.Fatalf("missing built-in preset %q", tc.name)
			}
			if spec.OutputFormat != OutputFormatJSONLines {
				t.Fatalf("preset %q output format = %q, want %q", tc.name, spec.OutputFormat, OutputFormatJSONLines)
			}
			if spec.OutputParser == nil {
				t.Fatalf("preset %q missing OutputParser", tc.name)
			}

			var usage UsageMetrics
			textEv := ParseStructuredJSONLine([]byte(tc.textLine), spec.OutputParser, &usage)
			if textEv.Text == "" || !strings.Contains(textEv.Text, "done") {
				t.Fatalf("text event = %+v, want assistant text", textEv)
			}
			if usage.Input != tc.wantInput || usage.Output != tc.wantOutput {
				t.Fatalf("usage = %+v, want input=%d output=%d", usage, tc.wantInput, tc.wantOutput)
			}

			toolEv := ParseStructuredJSONLine([]byte(tc.toolLine), spec.OutputParser, nil)
			if toolEv.ToolName != tc.wantTool || toolEv.FilePath != tc.wantFile {
				t.Fatalf("tool event = %+v, want tool=%q file=%q", toolEv, tc.wantTool, tc.wantFile)
			}
			if toolEv.Milestone != "tool:"+tc.wantTool+" main.go" {
				t.Fatalf("tool milestone = %q, want %q", toolEv.Milestone, "tool:"+tc.wantTool+" main.go")
			}

			var det ToolLoopDetector
			var loopErr error
			for i := 0; i < 3; i++ {
				errEv := ParseStructuredJSONLine([]byte(tc.errorLine), spec.OutputParser, nil)
				if errEv.ModelErr == "" || errEv.ToolName != tc.wantTool || errEv.FilePath != tc.wantFile {
					t.Fatalf("iteration %d error event = %+v", i, errEv)
				}
				loopErr = det.ObserveToolResult(errEv.ToolName, errEv.FilePath, errEv.ModelErr != "")
				if i < 2 && loopErr != nil {
					t.Fatalf("unexpected early loop error at iteration %d: %v", i, loopErr)
				}
			}
			if loopErr == nil || !strings.Contains(loopErr.Error(), "loop detected") {
				t.Fatalf("expected loop detected on repeated failing tool calls, got %v", loopErr)
			}

			args, useStdin := spec.BuildArgs(RunRequest{Prompt: "audit diff", Model: "m1"}, true)
			if useStdin {
				t.Fatalf("preset %q audit unexpected stdin prompt mode", tc.name)
			}
			if strings.Join(args, "|") != strings.Join(tc.wantAudit, "|") {
				t.Fatalf("preset %q audit args = %v, want %v", tc.name, args, tc.wantAudit)
			}
			promptCount := 0
			for _, arg := range args {
				if arg == "audit diff" {
					promptCount++
				}
			}
			if promptCount != 1 {
				t.Fatalf("preset %q audit prompt occurrences = %d, want 1", tc.name, promptCount)
			}
		})
	}
}

func TestPiAdapterBinaryNameAndConfigureProcessGroup(t *testing.T) {
	a := &PiAdapter{}
	if got := a.BinaryName(); got != "pi" {
		t.Fatalf("PiAdapter.BinaryName() = %q, want %q", got, "pi")
	}

	cmd := exec.Command("sh", "-c", "sleep 10")
	ConfigureProcessGroup(cmd)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("expected Setpgid=true, got %+v", cmd.SysProcAttr)
	}
	if cmd.WaitDelay != 2*time.Second {
		t.Fatalf("expected WaitDelay=2s, got %v", cmd.WaitDelay)
	}
	if cmd.Cancel == nil {
		t.Fatal("expected non-nil Cancel func")
	}
	if err := cmd.Cancel(); err != nil {
		t.Fatalf("Cancel() with nil Process should return nil, got %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	bgCmd := exec.CommandContext(ctx, "sh", "-c", "sleep 10")
	ConfigureProcessGroup(bgCmd)
	if err := bgCmd.Run(); err == nil {
		t.Fatal("expected canceled process group command to return error")
	}
}

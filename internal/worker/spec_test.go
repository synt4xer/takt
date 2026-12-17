package worker

import (
	"strings"
	"testing"
)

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

func containsArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func TestBuiltinRunnerPermissionAndThinkingArgs(t *testing.T) {
	specs := DefaultRunnerSpecs()

	claudeArgs, claudeStdin := specs["claude"].BuildArgs(RunRequest{Prompt: "fix bug", Model: "m1", Thinking: "high"}, false)
	if claudeStdin {
		t.Fatal("claude: expected arg prompt mode for small prompt")
	}
	for _, want := range []string{"--permission-mode", "acceptEdits", "--effort", "high"} {
		if !containsArg(claudeArgs, want) {
			t.Fatalf("claude args = %v, want %q", claudeArgs, want)
		}
	}

	codexArgs, _ := specs["codex"].BuildArgs(RunRequest{Prompt: "fix bug", Model: "m1", Thinking: "medium"}, false)
	for _, want := range []string{"--full-auto", "-c", "model_reasoning_effort=medium"} {
		if !containsArg(codexArgs, want) {
			t.Fatalf("codex args = %v, want %q", codexArgs, want)
		}
	}

	kiroArgs, _ := specs["kiro"].BuildArgs(RunRequest{Prompt: "fix bug", Thinking: "low"}, false)
	if !containsArg(kiroArgs, "--trust-all-tools") {
		t.Fatalf("kiro args = %v, want --trust-all-tools", kiroArgs)
	}

	for name, spec := range specs {
		if len(spec.ThinkingArgs) == 0 {
			t.Fatalf("preset %q missing ThinkingArgs", name)
		}
		args, _ := spec.BuildArgs(RunRequest{Prompt: "fix bug", Model: "m1", Thinking: "high"}, false)
		if !containsArg(args, "high") && !containsArg(args, "model_reasoning_effort=high") {
			t.Fatalf("preset %q args = %v, want expanded thinking value", name, args)
		}
		for _, arg := range args {
			if strings.Contains(arg, "{{thinking}}") || strings.Contains(arg, "{{model}}") {
				t.Fatalf("preset %q left template placeholder in args: %v", name, args)
			}
		}
	}
}

func TestBuildArgsStdinFallbackStripsPromptPairFlag(t *testing.T) {
	largePrompt := strings.Repeat("x", LargePromptStdinThreshold+1)
	specs := DefaultRunnerSpecs()

	for _, name := range []string{"commandcode", "claude"} {
		args, useStdin := specs[name].BuildArgs(RunRequest{Prompt: largePrompt, Model: "m1", Thinking: "high"}, false)
		if !useStdin {
			t.Fatalf("%s: expected stdin fallback for large prompt", name)
		}
		for _, arg := range args {
			if arg == "-p" || arg == "{{prompt}}" || arg == largePrompt {
				t.Fatalf("%s: dangling prompt flag or placeholder in stdin args: %v", name, args)
			}
		}
		if name == "commandcode" && (len(args) == 0 || args[0] != "--skip-onboarding") {
			t.Fatalf("commandcode: --skip-onboarding misplaced after stdin fallback: %v", args)
		}
	}

	custom := RunnerSpec{
		Binary:        "custom-cli",
		Args:          []string{"-p", "{{prompt}}", "--verbose"},
		ThinkingArgs:  []string{"--effort", "{{thinking}}"},
		PromptMode:    PromptModeArg,
		StdinFallback: true,
		StdinArgs:     []string{"--stdin"},
	}
	args, useStdin := custom.BuildArgs(RunRequest{Prompt: largePrompt, Thinking: "medium"}, false)
	if !useStdin {
		t.Fatal("custom: expected stdin fallback")
	}
	want := []string{"--verbose", "--effort", "medium", "--stdin"}
	if strings.Join(args, "|") != strings.Join(want, "|") {
		t.Fatalf("custom stdin args = %v, want %v", args, want)
	}
}

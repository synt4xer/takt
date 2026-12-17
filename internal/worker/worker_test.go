package worker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

func TestFormatPiJSONEvent(t *testing.T) {
	cases := []struct {
		name     string
		line     string
		wantOK   bool
		contains string
		wantErr  string
	}{
		{
			name:     "tool start bash",
			line:     `{"type":"tool_execution_start","toolCallId":"1","toolName":"bash","args":{"command":"go test -race ./..."}}`,
			wantOK:   true,
			contains: "[T1] -> bash: go test -race ./...",
		},
		{
			name:     "tool end bash ok",
			line:     `{"type":"tool_execution_end","toolCallId":"1","toolName":"bash","isError":false,"durationMs":420}`,
			wantOK:   true,
			contains: "[T1] <- bash ok (420ms)",
		},
		{
			name:   "tool end read_file ok ignored",
			line:   `{"type":"tool_execution_end","toolCallId":"2","toolName":"read_file","isError":false,"durationMs":12}`,
			wantOK: false,
		},
		{
			name:     "tool end error",
			line:     `{"type":"tool_execution_end","toolCallId":"3","toolName":"edit_file","isError":true,"durationMs":15}`,
			wantOK:   true,
			contains: "[T1] !! edit_file failed",
		},
		{
			name:     "message_end error",
			line:     `{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"rate limit exceeded"}}`,
			wantOK:   true,
			contains: "[T1] !! model error: rate limit exceeded",
			wantErr:  "rate limit exceeded",
		},
		{
			name:   "noisy message_update ignored",
			line:   `{"type":"message_update","delta":"hello"}`,
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, errMsg, ok := FormatPiJSONEvent("T1", []byte(tc.line))
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (msg=%q)", ok, tc.wantOK, msg)
			}
			if tc.contains != "" && !strings.Contains(msg, tc.contains) {
				t.Fatalf("msg = %q, want substring %q", msg, tc.contains)
			}
			if tc.wantErr != "" && errMsg != tc.wantErr {
				t.Fatalf("errMsg = %q, want %q", errMsg, tc.wantErr)
			}
		})
	}
}

func TestExtractPiUsage(t *testing.T) {
	line := `{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":1200,"output":300,"cacheRead":3600,"cacheWrite":200,"cost":{"total":0.0125}}}}`
	u, ok := ExtractPiUsage([]byte(line))
	if !ok {
		t.Fatal("expected ExtractPiUsage to succeed")
	}
	if u.Input != 1200 || u.Output != 300 || u.CacheRead != 3600 || u.CacheWrite != 200 {
		t.Fatalf("unexpected usage values: %+v", u)
	}
	if got := u.CacheHitPct(); got != 75 {
		t.Fatalf("CacheHitPct = %.2f, want 75", got)
	}
	if s := u.Summary(); !strings.Contains(s, "cache=75%") || !strings.Contains(s, "in=1200") {
		t.Fatalf("unexpected summary: %q", s)
	}
}

func TestIsRateLimitErrorAndLimiter(t *testing.T) {
	if !IsRateLimitError("HTTP 429 Too Many Requests", nil) {
		t.Fatalf("expected 429 to be detected")
	}
	if IsRateLimitError("", os.ErrInvalid) {
		t.Fatalf("did not expect os.ErrInvalid to be rate limit")
	}
	if !IsRateLimitError("error: rate_limit_exceeded", nil) {
		t.Fatalf("expected rate_limit_exceeded to be detected")
	}
	if IsRateLimitError("syntax error: unexpected EOF", nil) {
		t.Fatalf("did not expect syntax error to be treated as rate limit")
	}

	rl := NewRateLimiter(4)
	if rl.ActiveLimit() != 4 {
		t.Fatalf("expected initial activeLimit=4, got %d", rl.ActiveLimit())
	}
	d1 := rl.RecordRateLimit()
	if d1 < RateLimitBaseBackoff {
		t.Fatalf("expected backoff >= %v, got %v", RateLimitBaseBackoff, d1)
	}
	if rl.ActiveLimit() != 2 {
		t.Fatalf("expected activeLimit halved to 2, got %d", rl.ActiveLimit())
	}
	rl.RecordRateLimit()
	if rl.ActiveLimit() != 1 {
		t.Fatalf("expected activeLimit halved to 1, got %d", rl.ActiveLimit())
	}
	rl.RecordSuccess()
	if rl.ActiveLimit() != 4 {
		t.Fatalf("expected activeLimit restored to 4 after success, got %d", rl.ActiveLimit())
	}
}

func TestRunPiWorkerIdleWatchdog(t *testing.T) {
	binDir := t.TempDir()
	fakePi := filepath.Join(binDir, "pi")
	script := "#!/bin/sh\necho '{\"type\":\"agent_start\"}'\nsleep 10\n"
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	repoRoot := t.TempDir()
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := (&PiAdapter{}).Run(ctx, RunRequest{
		TaskID:      "T1",
		WorkDir:     repoRoot,
		Model:       "test-model",
		Thinking:    "low",
		Prompt:      "hi",
		Env:         os.Environ(),
		Attempt:     1,
		MaxAttempts: 3,
		IdleTimeout: 150 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected idle timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "idle timeout") && !strings.Contains(res.RawOutput, "idle timeout") {
		t.Fatalf("expected idle timeout error message, got err=%v raw=%q", err, res.RawOutput)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected idle watchdog to abort quickly, took %s", elapsed)
	}
}

func TestToolLoopDetectorNeedFileAndClassify(t *testing.T) {
	var det ToolLoopDetector
	startEv := []byte(`{"type":"tool_execution_start","toolName":"edit","args":{"path":"main.go"}}`)
	failEv := []byte(`{"type":"tool_execution_end","toolName":"edit","isError":true}`)
	okEv := []byte(`{"type":"tool_execution_end","toolName":"edit","isError":false}`)

	for i := 0; i < 2; i++ {
		if err := det.Observe(startEv); err != nil {
			t.Fatal(err)
		}
		if err := det.Observe(failEv); err != nil {
			t.Fatalf("unexpected early loop trigger at %d: %v", i, err)
		}
	}
	if err := det.Observe(okEv); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		_ = det.Observe(startEv)
		err := det.Observe(failEv)
		if i < 2 && err != nil {
			t.Fatalf("unexpected early trigger at %d: %v", i, err)
		}
		if i == 2 && (err == nil || !strings.Contains(err.Error(), "loop detected")) {
			t.Fatalf("expected loop detected on 3rd identical failure, got %v", err)
		}
	}

	needLine := []byte(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Blocked.\nNEED_FILE: internal/auth.go — need interface definition"}]}}`)
	if req := ExtractNeedFileRequest(needLine); !strings.HasPrefix(req, "NEED_FILE: internal/auth.go") {
		t.Fatalf("expected NEED_FILE extraction, got %q", req)
	}

	if got := ClassifyFailureReason("worker idle timeout after 5m"); got != "timeout" {
		t.Fatalf("classify timeout = %q", got)
	}
	if got := ClassifyFailureReason("undefined: fooBar"); got != "compile" {
		t.Fatalf("classify compile = %q", got)
	}
}

func TestSandboxAndSecretHygiene(t *testing.T) {
	rawEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/tmp/home",
		"GOPATH=/tmp/go",
		"OPENAI_API_KEY=sk-test-allowed",
		"DATABASE_URL=postgres://secret",
		"AWS_SECRET_ACCESS_KEY=aws-secret",
		"APP_SECRET=top-secret",
		"DB_PASSWORD=hunter2",
		"RANDOM_UNLISTED=drop-me",
	}
	clean := SanitizeWorkerEnv(rawEnv, []string{"r1"}, []string{"r2"})
	joined := strings.Join(clean, "\n")
	for _, want := range []string{"PATH=/usr/bin:/bin", "HOME=/tmp/home", "GOPATH=/tmp/go", "OPENAI_API_KEY=sk-test-allowed", "AGY_RULES_EXCLUDE=r1", "AGY_RULES_FORCE_INLINE=r2"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected sanitized env to contain %q, got:\n%s", want, joined)
		}
	}
	for _, forbid := range []string{"DATABASE_URL", "AWS_SECRET_ACCESS_KEY", "APP_SECRET", "DB_PASSWORD", "RANDOM_UNLISTED"} {
		if strings.Contains(joined, forbid) {
			t.Fatalf("expected sanitized env to strip %q, got:\n%s", forbid, joined)
		}
	}

	srcRoot := t.TempDir()
	cmdPlain, err := WrapSandboxCmd(context.Background(), srcRoot, false, "echo", "hi")
	if err != nil || filepath.Base(cmdPlain.Path) != "echo" {
		t.Fatalf("expected plain echo command, got path=%q err=%v", cmdPlain.Path, err)
	}
	cmdSB, err := WrapSandboxCmd(context.Background(), srcRoot, true, "echo", "hi")
	if err == nil && filepath.Base(cmdSB.Path) != "sandbox-exec" && filepath.Base(cmdSB.Path) != "bwrap" {
		t.Fatalf("expected sandbox-exec or bwrap wrapper, got %q", cmdSB.Path)
	}
}

func TestSanitizeWorkerEnvGoToolchainAllowlist(t *testing.T) {
	rawEnv := []string{
		"PATH=/usr/bin:/bin",
		"GOPATH=/tmp/go",
		"GOROOT=/usr/local/go",
		"GOCACHE=/tmp/gocache",
		"GOMODCACHE=/tmp/gomodcache",
		"GOTOOLCHAIN=local",
		"GOPROXY=https://proxy.golang.org",
		"GOFLAGS=-mod=readonly",
		"CGO_ENABLED=1",
		"CGO_CFLAGS=-O2",
		"GOOGLE_API_KEY=google-secret",
		"GOOGLE_CLOUD_PROJECT=project-secret",
		"GOGS_TOKEN=gogs-secret",
		"GO_CUSTOM_VAR=should-be-dropped",
	}
	clean := SanitizeWorkerEnv(rawEnv, nil, nil)
	joined := strings.Join(clean, "\n")
	for _, want := range []string{"GOPATH=/tmp/go", "GOROOT=/usr/local/go", "GOCACHE=/tmp/gocache", "GOMODCACHE=/tmp/gomodcache", "GOTOOLCHAIN=local", "GOPROXY=https://proxy.golang.org", "GOFLAGS=-mod=readonly", "CGO_ENABLED=1", "CGO_CFLAGS=-O2"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected sanitized env to contain %q, got:\n%s", want, joined)
		}
	}
	for _, forbid := range []string{"GOOGLE_API_KEY", "GOOGLE_CLOUD_PROJECT", "GOGS_TOKEN", "GO_CUSTOM_VAR"} {
		if strings.Contains(joined, forbid) {
			t.Fatalf("expected sanitized env to strip %q, got:\n%s", forbid, joined)
		}
	}
}

func TestCommandAdapterBuildWorkerEnvPreservesAgyRules(t *testing.T) {
	adapter := &CommandAdapter{AdapterName: "env-test", Spec: RunnerSpec{Binary: "true"}}
	env := adapter.buildWorkerEnv([]string{
		"PATH=/usr/bin:/bin",
		"GOPATH=/tmp/go",
		"GOCACHE=/tmp/gocache",
		"CGO_ENABLED=1",
		"GOOGLE_API_KEY=google-secret",
		"GOGS_TOKEN=gogs-secret",
	}, []string{"rule-a", "rule-b"}, []string{"rule-c"})
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"AGY_RULES_EXCLUDE=rule-a,rule-b",
		"AGY_RULES_FORCE_INLINE=rule-c",
		"GOPATH=/tmp/go",
		"GOCACHE=/tmp/gocache",
		"CGO_ENABLED=1",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected worker env to contain %q, got:\n%s", want, joined)
		}
	}
	for _, forbid := range []string{"GOOGLE_API_KEY", "GOGS_TOKEN"} {
		if strings.Contains(joined, forbid) {
			t.Fatalf("expected worker env to strip %q, got:\n%s", forbid, joined)
		}
	}
}

type testMockWorkerAdapter struct {
	name string
}

func (a *testMockWorkerAdapter) Name() string { return a.name }

func (a *testMockWorkerAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if req.OnProgress != nil {
		req.OnProgress("mock:running")
	}
	return RunResult{
		AssistantText: "STATUS: PASS\nFILES_MODIFIED: a.go\nCHECKS: ok\nBLOCKER: none",
		Usage: UsageMetrics{
			Input:     100,
			Output:    50,
			CacheRead: 80,
		},
		Duration: 10 * time.Millisecond,
	}, nil
}

func TestWorkerAdapterRegistry(t *testing.T) {
	reg := NewRegistry()
	reg.Register(&testMockWorkerAdapter{name: "mock-runner"})
	var milestones []string
	adapter, err := reg.Get("mock-runner")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	res, err := adapter.Run(context.Background(), RunRequest{
		TaskID: "t1",
		Prompt: "hello",
		OnProgress: func(m string) {
			milestones = append(milestones, m)
		},
	})
	if err != nil {
		t.Fatalf("adapter.Run failed: %v", err)
	}
	if !strings.Contains(res.AssistantText, "STATUS: PASS") || res.Usage.Input != 100 || len(milestones) != 1 {
		t.Fatalf("unexpected adapter result: %+v milestones=%v", res, milestones)
	}
	if _, err := reg.Get("nonexistent-adapter"); err == nil {
		t.Fatalf("expected error for unknown adapter")
	}
}

func TestProcessPiLineSinglePassParity(t *testing.T) {
	det := &ToolLoopDetector{}
	var usage UsageMetrics

	startLine := []byte(`{"type":"tool_execution_start","toolName":"read","args":{"path":"internal/auth.go"}}`)
	req, loopErr, milestone, modelErr, _, ok := processPiLine("T1", startLine, det, &usage)
	if req != "" || loopErr != nil || modelErr != "" || !ok || milestone != "[T1] -> read: internal/auth.go" {
		t.Fatalf("unexpected startLine result: req=%q loopErr=%v milestone=%q modelErr=%q ok=%v", req, loopErr, milestone, modelErr, ok)
	}

	usageLine := []byte(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"done!"}],"usage":{"input":120,"output":30,"cacheRead":50,"cacheWrite":10}}}`)
	req, loopErr, milestone, modelErr, assistantText, ok := processPiLine("T1", usageLine, det, &usage)
	if req != "" || loopErr != nil || modelErr != "" || ok || usage.Input != 120 || usage.Output != 30 || assistantText != "done!" {
		t.Fatalf("unexpected usageLine result: usage=%+v req=%q loopErr=%v text=%q ok=%v", usage, req, loopErr, assistantText, ok)
	}

	needJSON := []byte(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"NEED_FILE: internal/db.go — schema"}]}}`)
	req, _, _, _, _, _ = processPiLine("T1", needJSON, det, &usage)
	if !strings.HasPrefix(req, "NEED_FILE: internal/db.go") {
		t.Fatalf("expected JSON NEED_FILE extraction, got %q", req)
	}

	needPlain := []byte(`NEED_FILE: internal/plain.go — plain text fallback`)
	req, _, _, _, _, _ = processPiLine("T1", needPlain, det, &usage)
	if !strings.HasPrefix(req, "NEED_FILE: internal/plain.go") {
		t.Fatalf("expected plain NEED_FILE extraction, got %q", req)
	}

	errModel := []byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"rate limit exceeded"}}`)
	_, _, milestone, modelErr, _, ok = processPiLine("T1", errModel, det, &usage)
	if !ok || modelErr != "rate limit exceeded" || !strings.Contains(milestone, "model error") {
		t.Fatalf("unexpected model error result: ok=%v modelErr=%q milestone=%q", ok, modelErr, milestone)
	}

	failLine := []byte(`{"type":"tool_execution_end","toolName":"read","isError":true,"durationMs":5}`)
	for i := 0; i < 3; i++ {
		_, _, _, _, _, _ = processPiLine("T1", startLine, det, &usage)
		_, loopErr, _, _, _, _ = processPiLine("T1", failLine, det, &usage)
		if i < 2 && loopErr != nil {
			t.Fatalf("unexpected early loop error at %d: %v", i, loopErr)
		}
		if i == 2 && (loopErr == nil || !strings.Contains(loopErr.Error(), "loop detected")) {
			t.Fatalf("expected loop detected on 3rd failure, got %v", loopErr)
		}
	}
}

func TestDefaultRunnerSpecsAndBuildArgs(t *testing.T) {
	specs := DefaultRunnerSpecs()
	for _, name := range []string{"opencode", "commandcode", "kiro", "kilo", "kilocode", "cursor", "claude", "codex", "copilot", "github-copilot"} {
		spec, ok := specs[name]
		if !ok {
			t.Fatalf("expected built-in runner spec %q", name)
		}
		if strings.TrimSpace(spec.Binary) == "" {
			t.Fatalf("expected non-empty binary for %q", name)
		}
	}

	args, useStdin := specs["opencode"].BuildArgs(RunRequest{Prompt: "fix bug", Model: "openai/gpt-4o"}, false)
	if useStdin {
		t.Fatalf("expected arg prompt mode for opencode")
	}
	want := []string{"run", "--auto", "--format", "json", "--model", "openai/gpt-4o", "fix bug"}
	if strings.Join(args, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected opencode args: got %v want %v", args, want)
	}

	argsNoModel, _ := specs["opencode"].BuildArgs(RunRequest{Prompt: "fix bug"}, false)
	wantNoModel := []string{"run", "--auto", "--format", "json", "fix bug"}
	if strings.Join(argsNoModel, "|") != strings.Join(wantNoModel, "|") {
		t.Fatalf("unexpected opencode args without model: got %v want %v", argsNoModel, wantNoModel)
	}

	cmdArgs, _ := specs["commandcode"].BuildArgs(RunRequest{Prompt: "lint", Model: "gpt-5"}, false)
	wantCmd := []string{"-p", "lint", "--skip-onboarding", "--verbose", "--output-format", "json", "--model", "gpt-5"}
	if strings.Join(cmdArgs, "|") != strings.Join(wantCmd, "|") {
		t.Fatalf("unexpected commandcode args: got %v want %v", cmdArgs, wantCmd)
	}

	stdinSpec := RunnerSpec{
		Binary:       "custom-agent",
		Args:         []string{"exec"},
		ModelArgs:    []string{"-m", "{{model}}"},
		ThinkingArgs: []string{"-t", "{{thinking}}"},
		PromptMode:   PromptModeStdin,
	}
	sArgs, sUseStdin := stdinSpec.BuildArgs(RunRequest{Prompt: "hello", Model: "m1", Thinking: "high"}, false)
	if !sUseStdin {
		t.Fatalf("expected stdin prompt mode")
	}
	wantS := []string{"exec", "-m", "m1", "-t", "high"}
	if strings.Join(sArgs, "|") != strings.Join(wantS, "|") {
		t.Fatalf("unexpected stdin spec args: got %v want %v", sArgs, wantS)
	}
}

func TestCommandAdapterStreamingStdinAndIdleTimeout(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "mock-agent.sh")
	body := `#!/bin/sh
set -eu
prompt=$(cat)
echo "{\"type\":\"tool\",\"tool\":\"read\",\"text\":\"reading\"}"
echo "{\"type\":\"message\",\"text\":\"prompt=${prompt} key=${CUSTOM_AGENT_KEY:-none} static=${STATIC_FLAG:-none}\",\"usage\":{\"input_tokens\":42,\"output_tokens\":8}}"
echo "stderr progress" >&2
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	adapter := &CommandAdapter{
		AdapterName: "custom-json",
		Spec: RunnerSpec{
			Binary:       script,
			PromptMode:   PromptModeStdin,
			OutputFormat: OutputFormatJSONLines,
			EnvAllow:     []string{"CUSTOM_AGENT_KEY"},
			Env:          map[string]string{"STATIC_FLAG": "enabled"},
		},
	}

	logPath := filepath.Join(tmp, "logs", "T1.log")
	var milestones []string
	res, err := adapter.Run(context.Background(), RunRequest{
		TaskID:      "T1",
		WorkDir:     tmp,
		Prompt:      "implement feature",
		LogPath:     logPath,
		Attempt:     1,
		MaxAttempts: 3,
		Env:         []string{"CUSTOM_AGENT_KEY=secret123", "PATH=" + os.Getenv("PATH")},
		OnProgress: func(m string) {
			milestones = append(milestones, m)
		},
	})
	if err != nil {
		t.Fatalf("CommandAdapter.Run failed: %v", err)
	}
	if !strings.Contains(res.AssistantText, "prompt=implement feature key=secret123 static=enabled") {
		t.Fatalf("unexpected AssistantText: %q", res.AssistantText)
	}
	if res.Usage.Input != 42 || res.Usage.Output != 8 {
		t.Fatalf("unexpected Usage: %+v", res.Usage)
	}
	if len(milestones) == 0 {
		t.Fatalf("expected streaming milestones, got none")
	}
	logData, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(logData), "=== Attempt 1/3 (runner=custom-json, model=default, thinking=)") || !strings.Contains(string(logData), "[stderr] stderr progress") {
		t.Fatalf("unexpected log file content: %q err=%v", string(logData), err)
	}

	// Verify NEED_FILE triggers ErrScopeExpansion
	needScript := filepath.Join(tmp, "need-agent.sh")
	if err := os.WriteFile(needScript, []byte("#!/bin/sh\necho 'NEED_FILE: internal/missing.go — need types'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	needAdapter := &CommandAdapter{AdapterName: "need", Spec: RunnerSpec{Binary: needScript}}
	_, needErr := needAdapter.Run(context.Background(), RunRequest{WorkDir: tmp, Prompt: "go"})
	if !errors.Is(needErr, ErrScopeExpansion) {
		t.Fatalf("expected ErrScopeExpansion, got %v", needErr)
	}

	// Verify IdleTimeout triggers on stalled non-pi runner
	stallScript := filepath.Join(tmp, "stall-agent.sh")
	if err := os.WriteFile(stallScript, []byte("#!/bin/sh\nsleep 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stallAdapter := &CommandAdapter{AdapterName: "stall", Spec: RunnerSpec{Binary: stallScript}}
	_, stallErr := stallAdapter.Run(context.Background(), RunRequest{WorkDir: tmp, Prompt: "go", IdleTimeout: 120 * time.Millisecond})
	if stallErr == nil || !strings.Contains(stallErr.Error(), "idle timeout") {
		t.Fatalf("expected idle timeout error, got %v", stallErr)
	}
}

func TestNewRegistryWithSpecsAndUserConfig(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "runners.json")
	if err := os.WriteFile(cfgPath, []byte(`{"my-cli":{"binary":"my-cli-bin","args":["run","{{prompt}}"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TAKT_RUNNERS_CONFIG", cfgPath)

	userSpecs, err := LoadUserRunnerSpecs()
	if err != nil {
		t.Fatalf("LoadUserRunnerSpecs failed: %v", err)
	}
	reg := NewRegistryWithSpecs(userSpecs)
	adapter, err := reg.Get("my-cli")
	if err != nil {
		t.Fatalf("expected my-cli in registry: %v", err)
	}
	bp, ok := adapter.(BinaryProvider)
	if !ok || bp.BinaryName() != "my-cli-bin" {
		t.Fatalf("expected BinaryName my-cli-bin, got %v", adapter)
	}
}

func TestIsNonRetryableError(t *testing.T) {
	if reason, ok := IsNonRetryableError("", exec.ErrNotFound); !ok || reason != "missing_binary" {
		t.Fatalf("expected missing_binary for ErrNotFound, got (%q, %v)", reason, ok)
	}
	if reason, ok := IsNonRetryableError("Error: 401 Unauthorized - invalid api key", errors.New("exit status 1")); !ok || reason != "auth_failure" {
		t.Fatalf("expected auth_failure, got (%q, %v)", reason, ok)
	}
	if reason, ok := IsNonRetryableError("unknown flag: --bad-opt", errors.New("exit status 2")); !ok || reason != "invalid_config" {
		t.Fatalf("expected invalid_config, got (%q, %v)", reason, ok)
	}
	if reason, ok := IsNonRetryableError("429 Too Many Requests", errors.New("exit status 1")); ok {
		t.Fatalf("429 should be retryable, got (%q, %v)", reason, ok)
	}
	if reason, ok := IsNonRetryableError("undefined: mySymbol", errors.New("exit status 1")); ok {
		t.Fatalf("compile error should be retryable, got (%q, %v)", reason, ok)
	}
}

func TestParseStructuredJSONLineAndCustomParser(t *testing.T) {
	// 1. Anthropic/Claude-style nested message.content + tool_use + message.usage
	var u UsageMetrics
	claudeTool := []byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","name":"Edit","input":{"file_path":"internal/auth/token.go"}}],"usage":{"input_tokens":120,"output_tokens":45,"cache_read_input_tokens":80}}}`)
	ev := ParseStructuredJSONLine(claudeTool, nil, &u)
	if ev.ToolName != "Edit" || ev.FilePath != "internal/auth/token.go" || ev.Milestone != "tool:Edit token.go" {
		t.Fatalf("unexpected claude tool event: %+v", ev)
	}
	if u.Input != 120 || u.Output != 45 || u.CacheRead != 80 {
		t.Fatalf("unexpected claude usage: %+v", u)
	}

	// 2. Custom OutputParserSpec with custom dot-paths
	customSpec := &OutputParserSpec{
		TextPaths:  []string{"payload.msg"},
		ToolPaths:  []string{"payload.op"},
		FilePaths:  []string{"payload.target"},
		ErrorPaths: []string{"payload.err.detail"},
		UsagePath:  "stats.tokens",
	}
	var cu UsageMetrics
	customLine := []byte(`{"payload":{"op":"write_file","target":"pkg/app.go","msg":"NEED_FILE: pkg/types.go — missing"},"stats":{"tokens":{"input":50,"output":10}}}`)
	cev := ParseStructuredJSONLine(customLine, customSpec, &cu)
	if cev.ToolName != "write_file" || cev.FilePath != "pkg/app.go" || !strings.HasPrefix(cev.Text, "NEED_FILE: pkg/types.go") {
		t.Fatalf("unexpected custom parsed event: %+v", cev)
	}
	if cu.Input != 50 || cu.Output != 10 {
		t.Fatalf("unexpected custom usage: %+v", cu)
	}

	// 3. CommandAdapter.Run records ToolCalls, TouchedFiles, Usage, and triggers loop detector on repeated errors
	tmp := t.TempDir()
	script := filepath.Join(tmp, "structured-agent.sh")
	body := "#!/bin/sh\n" +
		"echo '{\"payload\":{\"op\":\"read_file\",\"target\":\"a.go\"}}'\n" +
		"echo '{\"payload\":{\"op\":\"edit_file\",\"target\":\"b.go\",\"msg\":\"updated b.go\"},\"stats\":{\"tokens\":{\"input\":10,\"output\":5}}}'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	adapter := &CommandAdapter{
		AdapterName: "custom-structured",
		Spec: RunnerSpec{
			Binary:       script,
			OutputFormat: OutputFormatJSONLines,
			OutputParser: customSpec,
		},
	}
	res, err := adapter.Run(context.Background(), RunRequest{WorkDir: tmp, Prompt: "run"})
	if err != nil {
		t.Fatalf("CommandAdapter.Run failed: %v", err)
	}
	if len(res.ToolCalls) != 2 || res.ToolCalls[0] != "read_file" || res.ToolCalls[1] != "edit_file" {
		t.Fatalf("unexpected ToolCalls: %v", res.ToolCalls)
	}
	if len(res.TouchedFiles) != 2 || res.TouchedFiles[0] != "a.go" || res.TouchedFiles[1] != "b.go" {
		t.Fatalf("unexpected TouchedFiles: %v", res.TouchedFiles)
	}
	if res.Usage.Input != 10 || res.Usage.Output != 5 || res.AssistantText != "updated b.go" {
		t.Fatalf("unexpected res: %+v", res)
	}
}

func TestCommandAdapterStructuredPresetTriggersLoopDetector(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "claude-structured-mock.sh")
	body := "#!/bin/sh\n" +
		"for i in 1 2 3; do\n" +
		"  echo '{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"tool_use\",\"name\":\"Edit\",\"input\":{\"file_path\":\"main.go\"}}]},\"error\":{\"message\":\"edit failed\"}}'\n" +
		"done\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	spec := DefaultRunnerSpecs()["claude"]
	spec.Binary = script
	adapter := &CommandAdapter{AdapterName: "claude-structured", Spec: spec}
	_, err := adapter.Run(context.Background(), RunRequest{WorkDir: tmp, Prompt: "audit"})
	if err == nil || !strings.Contains(err.Error(), "loop detected") {
		t.Fatalf("expected loop detected from structured preset adapter, got %v", err)
	}
}

func TestWrapSandboxCommandFailsWhenWrapperMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if err := CheckSandboxAvailable(); err == nil {
		t.Fatal("expected CheckSandboxAvailable to fail when PATH has no sandbox wrapper")
	}
	if _, _, err := WrapSandboxCommand(true, t.TempDir(), "echo", []string{"hi"}); err == nil {
		t.Fatal("expected WrapSandboxCommand to return error when sandbox wrapper is missing")
	}
}

func writeFakePiScript(t *testing.T, body string) {
	t.Helper()
	binDir := t.TempDir()
	fakePi := filepath.Join(binDir, "pi")
	if err := os.WriteFile(fakePi, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestPiAdapterUnifiedPathParity(t *testing.T) {
	t.Run("streams telemetry milestones and rotates logs", func(t *testing.T) {
		writeFakePiScript(t, "#!/bin/sh\n"+
			"echo '{\"type\":\"tool_execution_start\",\"toolName\":\"bash\",\"args\":{\"command\":\"echo ok\"}}'\n"+
			"echo '{\"type\":\"tool_execution_end\",\"toolName\":\"bash\",\"isError\":false,\"durationMs\":5}'\n"+
			"echo '{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"parity output\"}],\"usage\":{\"input\":12,\"output\":4,\"cacheRead\":2,\"cacheWrite\":1}}}'\n")

		workDir := t.TempDir()
		logPath := filepath.Join(workDir, "logs", "T1.log")
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			t.Fatal(err)
		}
		logFile, err := os.Create(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := logFile.Truncate(MaxTaskLogBytes); err != nil {
			_ = logFile.Close()
			t.Fatal(err)
		}
		_ = logFile.Close()

		var milestones []string
		res, err := (&PiAdapter{}).Run(context.Background(), RunRequest{
			TaskID:      "T1",
			WorkDir:     workDir,
			Model:       "test-model",
			Thinking:    "low",
			Prompt:      "hi",
			LogPath:     logPath,
			Attempt:     1,
			MaxAttempts: 2,
			OnProgress: func(m string) {
				milestones = append(milestones, m)
			},
		})
		if err != nil {
			t.Fatalf("PiAdapter.Run failed: %v", err)
		}
		if !strings.Contains(res.AssistantText, "parity output") {
			t.Fatalf("unexpected AssistantText: %q", res.AssistantText)
		}
		if res.Usage.Input != 12 || res.Usage.Output != 4 || res.Usage.CacheRead != 2 || res.Usage.CacheWrite != 1 {
			t.Fatalf("unexpected Usage: %+v", res.Usage)
		}
		if len(milestones) == 0 {
			t.Fatal("expected streaming milestones from pi events")
		}
		sawBash := false
		for _, m := range milestones {
			if strings.Contains(m, "-> bash: echo ok") {
				sawBash = true
				break
			}
		}
		if !sawBash {
			t.Fatalf("expected bash milestone, got %v", milestones)
		}
		if _, err := os.Stat(logPath + ".1"); err != nil {
			t.Fatalf("expected rotated log %s.1: %v", logPath, err)
		}
		logData, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logData), "=== Attempt 1/2 (runner=pi") || !strings.Contains(string(logData), "parity output") {
			t.Fatalf("unexpected log content: %q", string(logData))
		}
	})

	t.Run("extracts NEED_FILE requests", func(t *testing.T) {
		writeFakePiScript(t, "#!/bin/sh\n"+
			"echo '{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"NEED_FILE: internal/types.go — missing types\"}]}}'\n")

		_, err := (&PiAdapter{}).Run(context.Background(), RunRequest{
			TaskID:  "T1",
			WorkDir: t.TempDir(),
			Prompt:  "go",
		})
		if !errors.Is(err, ErrScopeExpansion) || !strings.Contains(err.Error(), "internal/types.go") {
			t.Fatalf("expected ErrScopeExpansion for NEED_FILE, got %v", err)
		}
	})

	t.Run("aborts repeated failing tool loops", func(t *testing.T) {
		writeFakePiScript(t, "#!/bin/sh\n"+
			"for i in 1 2 3; do\n"+
			"  echo '{\"type\":\"tool_execution_start\",\"toolName\":\"edit\",\"args\":{\"path\":\"main.go\"}}'\n"+
			"  echo '{\"type\":\"tool_execution_end\",\"toolName\":\"edit\",\"isError\":true,\"durationMs\":1}'\n"+
			"done\n")

		_, err := (&PiAdapter{}).Run(context.Background(), RunRequest{
			TaskID:  "T1",
			WorkDir: t.TempDir(),
			Prompt:  "go",
		})
		if err == nil || !strings.Contains(err.Error(), "loop detected") {
			t.Fatalf("expected loop detected error, got %v", err)
		}
	})

	t.Run("enforces idle timeout and kills process group", func(t *testing.T) {
		writeFakePiScript(t, "#!/bin/sh\n"+
			"echo '{\"type\":\"agent_start\"}'\n"+
			"sleep 10\n")

		start := time.Now()
		_, err := (&PiAdapter{}).Run(context.Background(), RunRequest{
			TaskID:      "T1",
			WorkDir:     t.TempDir(),
			Prompt:      "go",
			IdleTimeout: 120 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "idle timeout") {
			t.Fatalf("expected idle timeout error, got %v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("expected idle watchdog to terminate quickly, took %s", elapsed)
		}
	})

	t.Run("sends SIGTERM before SIGKILL on timeout so worker can flush output", func(t *testing.T) {
		writeFakePiScript(t, "#!/bin/sh\n"+
			"trap 'echo \"{\\\"type\\\":\\\"message_update\\\",\\\"assistantMessageEvent\\\":{\\\"type\\\":\\\"text_delta\\\",\\\"delta\\\":\\\"flushed-on-sigterm\\\"}}\"; kill $pid 2>/dev/null; exit 0' TERM\n"+
			"echo '{\"type\":\"agent_start\"}'\n"+
			"sleep 10 &\n"+
			"pid=$!\n"+
			"wait $pid\n")

		res, err := (&PiAdapter{}).Run(context.Background(), RunRequest{
			TaskID:    "T12-term",
			WorkDir:   t.TempDir(),
			Prompt:    "go",
			Timeout:   2 * time.Second,
			KillGrace: 3 * time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "timeout") {
			t.Fatalf("expected timeout error, got err=%v", err)
		}
		if !strings.Contains(res.RawOutput, "flushed-on-sigterm") {
			t.Fatalf("expected worker to flush output on SIGTERM before SIGKILL, got %q", res.RawOutput)
		}
		if got := ClassifyFailureReason(err.Error()); got != "timeout" {
			t.Fatalf("ClassifyFailureReason(%q) = %q, want timeout", err.Error(), got)
		}
	})

	t.Run("escalates to SIGKILL when worker ignores SIGTERM", func(t *testing.T) {
		writeFakePiScript(t, "#!/bin/sh\n"+
			"trap '' TERM\n"+
			"echo '{\"type\":\"agent_start\"}'\n"+
			"sleep 10\n")

		start := time.Now()
		_, err := (&PiAdapter{}).Run(context.Background(), RunRequest{
			TaskID:    "T12-kill",
			WorkDir:   t.TempDir(),
			Prompt:    "go",
			Timeout:   100 * time.Millisecond,
			KillGrace: 150 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "timeout") {
			t.Fatalf("expected timeout error, got %v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("expected SIGKILL escalation after KillGrace, took %s", elapsed)
		}
	})
}

func TestWrapSandboxCmdWithWriteDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	wtDir := t.TempDir()

	if err := CheckSandboxAvailable(); err != nil {
		t.Skipf("sandbox wrapper not available: %v", err)
	}

	specs := DefaultRunnerSpecs()
	claudeSpec, ok := specs["claude"]
	if !ok {
		t.Fatal("expected claude in DefaultRunnerSpecs")
	}
	if len(claudeSpec.SandboxWriteDirs) == 0 {
		t.Fatal("expected claude SandboxWriteDirs to be populated")
	}

	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0755); err != nil {
		t.Fatal(err)
	}

	cmd, err := WrapSandboxCmdWithWriteDirs(context.Background(), wtDir, true, claudeSpec.SandboxWriteDirs, "echo", "ok")
	if err != nil {
		t.Fatalf("WrapSandboxCmdWithWriteDirs failed: %v", err)
	}
	joined := strings.Join(cmd.Args, " ")
	wantClaudeDir := filepath.Join(home, ".claude")
	if !strings.Contains(joined, wantClaudeDir) {
		t.Fatalf("expected sandbox args to allow %q, got: %s", wantClaudeDir, joined)
	}
	if strings.Contains(joined, filepath.Join(home, ".pi")) {
		t.Fatalf("expected claude sandbox args not to include unrelated ~/.pi, got: %s", joined)
	}
}

func TestBuildArgsLargePromptStdinFallback(t *testing.T) {
	largePrompt := strings.Repeat("x", 128*1024+1)
	specs := DefaultRunnerSpecs()

	for _, name := range []string{"opencode", "commandcode", "claude", "codex", "kiro", "kilo", "cursor"} {
		spec := specs[name]
		args, useStdin := spec.BuildArgs(RunRequest{Prompt: largePrompt, Model: "m1"}, false)
		if !useStdin {
			t.Fatalf("%s: expected large prompt (>128KB) to fall back to stdin", name)
		}
		for _, a := range args {
			if strings.Contains(a, largePrompt) {
				t.Fatalf("%s: expected large prompt not to appear in CLI args when using stdin", name)
			}
		}
		if name == "codex" && (len(args) == 0 || args[len(args)-1] != "-") {
			t.Fatalf("codex: expected trailing '-' stdin arg, got %v", args)
		}
	}

	codexSmallArgs, codexSmallStdin := specs["codex"].BuildArgs(RunRequest{Prompt: "hello", Model: "m1"}, false)
	if codexSmallStdin {
		t.Fatalf("codex: expected small prompt not to use stdin")
	}
	if len(codexSmallArgs) < 3 || codexSmallArgs[2] != "hello" {
		t.Fatalf("codex: expected small prompt at args[2], got %v", codexSmallArgs)
	}
	for _, a := range codexSmallArgs {
		if a == "-" {
			t.Fatalf("codex: unexpected '-' arg for small prompt: %v", codexSmallArgs)
		}
	}

	piArgs, piStdin := piRunnerSpec().BuildArgs(RunRequest{Prompt: largePrompt, Model: "m1"}, false)
	if !piStdin {
		t.Fatal("pi: expected large prompt (>128KB) to fall back to stdin")
	}
	for _, a := range piArgs {
		if strings.Contains(a, largePrompt) {
			t.Fatal("pi: expected large prompt not to appear in CLI args when using stdin")
		}
	}
}

func TestMergeWorkerEnvDeduplication(t *testing.T) {
	base := []string{"PATH=/usr/bin", "FOO=old", "FOO=mid", "BAR=1"}
	merged := MergeWorkerEnv(base, map[string]string{
		"FOO": "new",
		"BAZ": "2",
	})
	counts := make(map[string]int)
	vals := make(map[string]string)
	for _, entry := range merged {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("unexpected env entry without '=': %q", entry)
		}
		counts[k]++
		vals[k] = v
	}
	if counts["FOO"] != 1 || vals["FOO"] != "new" {
		t.Fatalf("expected single FOO=new, got count=%d val=%q (env=%v)", counts["FOO"], vals["FOO"], merged)
	}
	if counts["PATH"] != 1 || counts["BAR"] != 1 || counts["BAZ"] != 1 || vals["BAZ"] != "2" {
		t.Fatalf("unexpected merged env: %v", merged)
	}
}

func TestBuildBwrapArgsPrecreatesMissingRunnerDirs(t *testing.T) {
	home := t.TempDir()
	wtDir := t.TempDir()
	missingDir := filepath.Join(home, ".config", "opencode")
	missingJSON := filepath.Join(home, ".claude.json")

	args := buildBwrapArgs(wtDir, home, []string{missingDir, missingJSON}, "opencode", []string{"run"})
	joined := strings.Join(args, " ")

	if _, err := os.Stat(missingDir); err != nil {
		t.Fatalf("expected missing runner dir %q to be pre-created, got err=%v", missingDir, err)
	}
	if !strings.Contains(joined, "--bind "+missingDir+" "+missingDir) {
		t.Fatalf("expected bwrap args to bind pre-created dir %q, got: %s", missingDir, joined)
	}
	if _, err := os.Stat(missingJSON); !os.IsNotExist(err) {
		t.Fatalf("expected .json file path %q not to be created as a directory, got err=%v", missingJSON, err)
	}
}

func TestLoadUserRunnerSpecs_EdgeCases(t *testing.T) {
	t.Run("missing env config file returns nil", func(t *testing.T) {
		t.Setenv("TAKT_RUNNERS_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
		specs, err := LoadUserRunnerSpecs()
		if err != nil || specs != nil {
			t.Fatalf("expected (nil, nil), got (%v, %v)", specs, err)
		}
	})

	t.Run("default home config path missing and present", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("TAKT_RUNNERS_CONFIG", "")
		t.Setenv("HOME", home)

		specs, err := LoadUserRunnerSpecs()
		if err != nil || specs != nil {
			t.Fatalf("expected (nil, nil) when default config missing, got (%v, %v)", specs, err)
		}

		cfgDir := filepath.Join(home, ".config", "takt")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "runners.json"), []byte(`{"custom":{"binary":"custom-bin"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		specs, err = LoadUserRunnerSpecs()
		if err != nil || specs["custom"].Binary != "custom-bin" {
			t.Fatalf("expected custom spec from HOME, got (%v, %v)", specs, err)
		}
	})

	t.Run("invalid json returns parse error", func(t *testing.T) {
		badFile := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(badFile, []byte(`{bad json`), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TAKT_RUNNERS_CONFIG", badFile)
		if _, err := LoadUserRunnerSpecs(); err == nil || !strings.Contains(err.Error(), "parse user runners config") {
			t.Fatalf("expected parse error, got %v", err)
		}
	})

	t.Run("directory path returns read error", func(t *testing.T) {
		t.Setenv("TAKT_RUNNERS_CONFIG", t.TempDir())
		if _, err := LoadUserRunnerSpecs(); err == nil || !strings.Contains(err.Error(), "read user runners config") {
			t.Fatalf("expected read error, got %v", err)
		}
	})
}

func TestRunnerToolGuidance(t *testing.T) {
	reg := NewRegistryWithSpecs(map[string]RunnerSpec{
		"custom": {
			Binary:       "custom-cli",
			ToolGuidance: "  Prefer custom_read and custom_edit over shell commands.  ",
		},
	})

	cases := []struct {
		name         string
		runner       string
		wantContains string
		wantEmpty    bool
	}{
		{name: "pi has native tool guidance", runner: "pi", wantContains: "read, edit, write, grep, find, ls"},
		{name: "opencode defaults to empty", runner: "opencode", wantEmpty: true},
		{name: "custom trims configured tool_guidance", runner: "custom", wantContains: "Prefer custom_read and custom_edit over shell commands."},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter, err := reg.Get(tc.runner)
			if err != nil {
				t.Fatalf("Get(%q) failed: %v", tc.runner, err)
			}
			provider, ok := adapter.(ToolGuidanceProvider)
			if !ok {
				t.Fatalf("adapter %q does not implement ToolGuidanceProvider", tc.runner)
			}
			got := provider.ToolGuidance()
			if tc.wantEmpty && got != "" {
				t.Fatalf("expected empty guidance, got %q", got)
			}
			if tc.wantContains != "" && !strings.Contains(got, tc.wantContains) {
				t.Fatalf("ToolGuidance() = %q, want substring %q", got, tc.wantContains)
			}
		})
	}
}

func TestTailRingBufferBoundedTailBehavior(t *testing.T) {
	r := newTailRingBuffer(16)
	if _, err := r.WriteString("0123456789"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WriteString("abcdef"); err != nil {
		t.Fatal(err)
	}
	if got := r.String(); got != "0123456789abcdef" || r.Len() != 16 {
		t.Fatalf("unexpected full buffer: %q len=%d", got, r.Len())
	}
	if _, err := r.WriteString("XYZ"); err != nil {
		t.Fatal(err)
	}
	if got := r.String(); got != "3456789abcdefXYZ" || r.Len() != 16 {
		t.Fatalf("unexpected wrapped tail: %q len=%d", got, r.Len())
	}
	if _, err := r.WriteString("0123456789abcdefghij"); err != nil {
		t.Fatal(err)
	}
	if got := r.String(); got != "456789abcdefghij" || r.Len() != 16 {
		t.Fatalf("unexpected oversized tail: %q len=%d", got, r.Len())
	}
}

func TestRunOutputCollectorBuffersBoundedOnMultiMBOutput(t *testing.T) {
	_, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	collector := newRunOutputCollector(
		RunRequest{TaskID: "T1"},
		RunnerSpec{OutputFormat: OutputFormatText},
		nil,
		make(chan struct{}, 1),
		cancel,
	)

	chunk := strings.Repeat("x", 1024)
	for i := 0; i < 2500; i++ {
		collector.consumeLine(streamLine{text: chunk})
	}
	last := "FINAL-TAIL-MARKER"
	collector.consumeLine(streamLine{text: last})

	if collector.rawBuf.Len() > workerOutputBufferCapBytes {
		t.Fatalf("rawBuf exceeded cap: %d > %d", collector.rawBuf.Len(), workerOutputBufferCapBytes)
	}
	if collector.assistantBuf.Len() > workerOutputBufferCapBytes {
		t.Fatalf("assistantBuf exceeded cap: %d > %d", collector.assistantBuf.Len(), workerOutputBufferCapBytes)
	}
	if got := collector.rawBuf.String(); !strings.HasSuffix(got, last) {
		t.Fatalf("expected rawBuf tail to contain %q, got tail %q", last, got[len(got)-len(last):])
	}
	if got := collector.assistantBuf.String(); !strings.HasSuffix(got, last) {
		t.Fatalf("expected assistantBuf tail to contain %q, got tail %q", last, got[len(got)-len(last):])
	}
}

func TestRunOutputCollectorLogWriterBuffersAndFlushes(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "worker.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()

	_, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	collector := newRunOutputCollector(
		RunRequest{TaskID: "T1"},
		RunnerSpec{OutputFormat: OutputFormatText},
		logFile,
		make(chan struct{}, 1),
		cancel,
	)
	collector.consumeLine(streamLine{text: "buffered line"})
	if info, err := logFile.Stat(); err != nil {
		t.Fatal(err)
	} else if info.Size() != 0 {
		t.Fatalf("expected log write to remain buffered before flush, size=%d", info.Size())
	}
	collector.flushLog()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "buffered line\n") {
		t.Fatalf("expected flushed log content, got %q", string(data))
	}
}

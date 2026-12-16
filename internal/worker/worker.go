package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// UsageMetrics captures token telemetry returned by a worker run.
type UsageMetrics struct {
	Input      int64 `json:"input,omitempty"`
	Output     int64 `json:"output,omitempty"`
	CacheRead  int64 `json:"cache_read,omitempty"`
	CacheWrite int64 `json:"cache_write,omitempty"`
}

// Add accumulates other into m.
func (m *UsageMetrics) Add(other UsageMetrics) {
	m.Input += other.Input
	m.Output += other.Output
	m.CacheRead += other.CacheRead
	m.CacheWrite += other.CacheWrite
}

// HasData reports whether any usage metric is non-zero.
func (m UsageMetrics) HasData() bool {
	return m.Input > 0 || m.Output > 0 || m.CacheRead > 0 || m.CacheWrite > 0
}

// CacheHitPct returns the prompt cache hit percentage across input + cache_read tokens.
func (m UsageMetrics) CacheHitPct() float64 {
	total := m.Input + m.CacheRead
	if total <= 0 {
		return 0
	}
	return (float64(m.CacheRead) / float64(total)) * 100
}

// Summary formats a compact human-readable token summary.
func (m UsageMetrics) Summary() string {
	if !m.HasData() {
		return ""
	}
	return fmt.Sprintf("in=%d out=%d cache=%.0f%%", m.Input, m.Output, m.CacheHitPct())
}

// RunRequest describes a single worker or verifier invocation.
type RunRequest struct {
	TaskID      string
	WorkDir     string
	Model       string
	Thinking    string
	Prompt      string
	LogPath     string
	Timeout     time.Duration
	IdleTimeout time.Duration
	KillGrace   time.Duration
	Sandbox     bool
	Env         []string
	AuditMode   bool
	Attempt     int
	MaxAttempts int
	OnProgress  func(milestone string)
}

// RunResult captures the output and telemetry of a worker invocation.
type RunResult struct {
	RawOutput     string
	AssistantText string
	Usage         UsageMetrics
	Duration      time.Duration
	ToolCalls     []string
	TouchedFiles  []string
}

// WorkerAdapter abstracts a CLI or programmatic coding/verifier runner
// (e.g. pi, claude, codex, or custom test doubles).
type WorkerAdapter interface {
	Name() string
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}

// Registry stores named WorkerAdapter implementations.
type Registry struct {
	mu       sync.RWMutex
	adapters map[string]WorkerAdapter
}

// NewRegistry returns a Registry pre-populated with built-in adapters.
func NewRegistry() *Registry {
	return NewRegistryWithSpecs(nil)
}

// NewRegistryWithSpecs returns a Registry pre-populated with built-in adapters
// plus custom RunnerSpec overrides/additions.
func NewRegistryWithSpecs(custom map[string]RunnerSpec) *Registry {
	r := &Registry{
		adapters: make(map[string]WorkerAdapter),
	}
	r.Register(&PiAdapter{})
	for name, spec := range DefaultRunnerSpecs() {
		r.Register(&CommandAdapter{AdapterName: name, Spec: spec})
	}
	for name, spec := range custom {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || strings.TrimSpace(spec.Binary) == "" {
			continue
		}
		if strings.EqualFold(trimmed, "pi") && strings.EqualFold(strings.TrimSpace(spec.Binary), "pi") && len(spec.Args) == 0 {
			continue
		}
		r.Register(&CommandAdapter{AdapterName: trimmed, Spec: spec})
	}
	return r
}

// Register adds or replaces a WorkerAdapter by its Name().
func (r *Registry) Register(adapter WorkerAdapter) {
	if adapter == nil || strings.TrimSpace(adapter.Name()) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adapters[strings.ToLower(strings.TrimSpace(adapter.Name()))] = adapter
}

// Get returns a registered WorkerAdapter by name (case-insensitive).
func (r *Registry) Get(name string) (WorkerAdapter, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		key = "pi"
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	adapter, ok := r.adapters[key]
	if !ok {
		return nil, fmt.Errorf("unknown worker adapter %q (available: %s)", name, strings.Join(r.Names(), ", "))
	}
	return adapter, nil
}

// Names returns sorted registered adapter names.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.adapters))
	for k := range r.adapters {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// PiAdapter executes the default `pi` CLI via the unified CommandAdapter path with JSONL stream telemetry.
type PiAdapter struct{}

func (p *PiAdapter) Name() string       { return "pi" }
func (p *PiAdapter) BinaryName() string { return "pi" }

func (p *PiAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	adapter := &CommandAdapter{AdapterName: "pi", Spec: piRunnerSpec()}
	return adapter.Run(ctx, req)
}

func piRunnerSpec() RunnerSpec {
	return RunnerSpec{
		Binary:           "pi",
		Args:             []string{"--mode", "json", "-p", "--no-session", "--tools", "read,bash,edit,write,grep,find,ls"},
		ModelArgs:        []string{"--model", "{{model}}"},
		ThinkingArgs:     []string{"--thinking", "{{thinking}}"},
		PromptMode:       PromptModeArg,
		OutputFormat:     OutputFormatPiJSONL,
		AuditArgs:        []string{"-p", "--no-session", "--no-tools"},
		SandboxWriteDirs: []string{".pi"},
		StdinFallback:    true,
	}
}

// CommandAdapter is a reusable WorkerAdapter for generic CLI agents (opencode, commandcode, kiro, kilo, cursor, claude, codex, or custom).
type CommandAdapter struct {
	AdapterName string
	Binary      string
	Spec        RunnerSpec
	ArgsBuilder func(req RunRequest) []string
}

func (c *CommandAdapter) Name() string { return c.AdapterName }

func (c *CommandAdapter) BinaryName() string {
	if strings.TrimSpace(c.Spec.Binary) != "" {
		return strings.TrimSpace(c.Spec.Binary)
	}
	return strings.TrimSpace(c.Binary)
}

func (c *CommandAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	start := time.Now()
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	workerCtx, workerCancel := context.WithCancelCause(ctx)
	defer workerCancel(nil)

	binary := c.BinaryName()
	if binary == "" {
		return RunResult{Duration: time.Since(start)}, fmt.Errorf("runner %q has empty binary", c.AdapterName)
	}

	var args []string
	var useStdin bool
	if c.ArgsBuilder != nil {
		args = c.ArgsBuilder(req)
	} else {
		args, useStdin = c.Spec.BuildArgs(req, req.AuditMode)
	}

	cmd, sbErr := WrapSandboxCmdWithWriteDirs(workerCtx, req.WorkDir, req.Sandbox, c.Spec.SandboxWriteDirs, binary, args...)
	if sbErr != nil {
		return RunResult{Duration: time.Since(start)}, sbErr
	}
	cmd.Dir = req.WorkDir
	killGrace := req.KillGrace
	if killGrace <= 0 {
		killGrace = defaultWorkerKillGrace
	}
	configureProcessGroupWithGrace(cmd, killGrace)

	baseEnv := req.Env
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	sanitized := SanitizeWorkerEnv(baseEnv, nil, nil)
	if len(c.Spec.EnvAllow) > 0 {
		allowedSet := make(map[string]bool, len(c.Spec.EnvAllow))
		for _, k := range c.Spec.EnvAllow {
			if upper := strings.ToUpper(strings.TrimSpace(k)); upper != "" && !deniedWorkerEnvExact[upper] {
				allowedSet[upper] = true
			}
		}
		present := make(map[string]bool, len(sanitized))
		for _, entry := range sanitized {
			if eq := strings.IndexByte(entry, '='); eq > 0 {
				present[strings.ToUpper(entry[:eq])] = true
			}
		}
		for _, src := range [][]string{baseEnv, os.Environ()} {
			for _, entry := range src {
				eq := strings.IndexByte(entry, '=')
				if eq <= 0 {
					continue
				}
				upper := strings.ToUpper(entry[:eq])
				if allowedSet[upper] && !present[upper] {
					sanitized = append(sanitized, entry)
					present[upper] = true
				}
			}
		}
	}
	cmd.Env = MergeWorkerEnv(sanitized, c.Spec.Env)

	if useStdin {
		cmd.Stdin = strings.NewReader(req.Prompt)
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return RunResult{Duration: time.Since(start)}, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return RunResult{Duration: time.Since(start)}, fmt.Errorf("stderr pipe: %w", err)
	}

	var logFile *os.File
	if req.LogPath != "" {
		_ = os.MkdirAll(filepath.Dir(req.LogPath), 0o755)
		_ = RotateLogIfNeeded(req.LogPath, MaxTaskLogBytes)
		if f, fErr := os.OpenFile(req.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); fErr == nil {
			logFile = f
			if req.Attempt > 0 && req.MaxAttempts > 0 {
				_, _ = fmt.Fprintf(logFile, "=== Attempt %d/%d (runner=%s, model=%s, thinking=%s) ===\n", req.Attempt, req.MaxAttempts, c.AdapterName, req.Model, req.Thinking)
			}
			defer logFile.Close()
		}
	}

	if err := cmd.Start(); err != nil {
		return RunResult{Duration: time.Since(start)}, fmt.Errorf("start %s (%s): %w", c.AdapterName, binary, err)
	}

	waitDone := make(chan struct{})
	stopEscalation := context.AfterFunc(workerCtx, func() {
		timer := time.NewTimer(killGrace)
		defer timer.Stop()
		select {
		case <-waitDone:
			return
		case <-timer.C:
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		}
	})

	activityCh := make(chan struct{}, 1)
	doneCh := make(chan struct{})
	if req.IdleTimeout > 0 {
		go func() {
			timer := time.NewTimer(req.IdleTimeout)
			defer timer.Stop()
			for {
				select {
				case <-doneCh:
					return
				case <-ctx.Done():
					return
				case <-activityCh:
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(req.IdleTimeout)
				case <-timer.C:
					workerCancel(fmt.Errorf("worker idle timeout after %s with no output", req.IdleTimeout))
					return
				}
			}
		}()
	}

	type streamLine struct {
		text     string
		isStderr bool
	}
	lineCh := make(chan streamLine, 64)
	var pipeWG sync.WaitGroup
	scanPipe := func(r io.Reader, isStderr bool) {
		defer pipeWG.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
		for sc.Scan() {
			lineCh <- streamLine{text: sc.Text(), isStderr: isStderr}
		}
	}
	pipeWG.Add(2)
	go scanPipe(stdoutPipe, false)
	go scanPipe(stderrPipe, true)
	go func() {
		pipeWG.Wait()
		close(lineCh)
	}()

	var (
		rawBuf       strings.Builder
		assistantBuf strings.Builder
		totalUsage   UsageMetrics
		loopDet      ToolLoopDetector
		scopeReq     string
		lastModelErr string
		toolCalls    []string
		touchedFiles []string
		seenTools    = make(map[string]bool)
		seenFiles    = make(map[string]bool)
		outFormat    = strings.ToLower(strings.TrimSpace(c.Spec.OutputFormat))
	)

	for sl := range lineCh {
		select {
		case activityCh <- struct{}{}:
		default:
		}
		if logFile != nil {
			if sl.isStderr {
				_, _ = logFile.WriteString("[stderr] " + sl.text + "\n")
			} else {
				_, _ = logFile.WriteString(sl.text + "\n")
			}
		}
		if rawBuf.Len() > 0 {
			rawBuf.WriteByte('\n')
		}
		rawBuf.WriteString(sl.text)

		if outFormat == OutputFormatPiJSONL && !sl.isStderr {
			if trimmed := strings.TrimSpace(sl.text); strings.HasPrefix(trimmed, "{") {
				var ev map[string]any
				if json.Unmarshal([]byte(trimmed), &ev) == nil {
					if txt := ExtractAssistantTextFromEvent(ev); txt != "" {
						if assistantBuf.Len() > 0 {
							assistantBuf.WriteByte('\n')
						}
						assistantBuf.WriteString(txt)
					}
				}
			}
			reqFile, loopErr, milestone, modelErr, ok := processPiLine(req.TaskID, []byte(sl.text), &loopDet, &totalUsage)
			if reqFile != "" {
				scopeReq = reqFile
				workerCancel(fmt.Errorf("%w: %s", ErrScopeExpansion, reqFile))
				continue
			}
			if loopErr != nil {
				workerCancel(loopErr)
				continue
			}
			if modelErr != "" {
				lastModelErr = modelErr
			}
			if ok && req.OnProgress != nil {
				req.OnProgress(milestone)
			}
			continue
		}

		if outFormat == OutputFormatJSONLines && !sl.isStderr {
			ev := ParseStructuredJSONLine([]byte(sl.text), c.Spec.OutputParser, &totalUsage)
			if ev.Text != "" || ev.Milestone != "" || ev.ModelErr != "" || ev.ToolName != "" || ev.FilePath != "" {
				if ev.ModelErr != "" {
					lastModelErr = ev.ModelErr
				}
				if ev.ToolName != "" && !seenTools[ev.ToolName] {
					seenTools[ev.ToolName] = true
					toolCalls = append(toolCalls, ev.ToolName)
				}
				if ev.FilePath != "" && !seenFiles[ev.FilePath] {
					seenFiles[ev.FilePath] = true
					touchedFiles = append(touchedFiles, ev.FilePath)
				}
				if ev.ToolName != "" || ev.ModelErr != "" {
					if loopErr := loopDet.ObserveToolResult(ev.ToolName, ev.FilePath, ev.ModelErr != ""); loopErr != nil {
						workerCancel(loopErr)
						continue
					}
				}
				if ev.Text != "" {
					if assistantBuf.Len() > 0 {
						assistantBuf.WriteByte('\n')
					}
					assistantBuf.WriteString(ev.Text)
					if reqFile := ExtractNeedFileRequest([]byte(ev.Text)); reqFile != "" {
						scopeReq = reqFile
						workerCancel(fmt.Errorf("%w: %s", ErrScopeExpansion, reqFile))
						continue
					}
				}
				if ev.Milestone != "" && req.OnProgress != nil {
					req.OnProgress(ev.Milestone)
				}
				continue
			}
		}

		if reqFile := ExtractNeedFileRequest([]byte(sl.text)); reqFile != "" {
			scopeReq = reqFile
			workerCancel(fmt.Errorf("%w: %s", ErrScopeExpansion, reqFile))
			continue
		}
		if !sl.isStderr {
			if assistantBuf.Len() > 0 {
				assistantBuf.WriteByte('\n')
			}
			assistantBuf.WriteString(sl.text)
		}
		if req.OnProgress != nil {
			trimmed := strings.TrimSpace(sl.text)
			if trimmed != "" {
				if len(trimmed) > 100 {
					trimmed = trimmed[:100] + "..."
				}
				req.OnProgress(trimmed)
			}
		}
	}

	close(doneCh)
	waitErr := cmd.Wait()
	close(waitDone)
	stopEscalation()

	res := RunResult{
		RawOutput:     rawBuf.String(),
		AssistantText: assistantBuf.String(),
		Usage:         totalUsage,
		Duration:      time.Since(start),
		ToolCalls:     toolCalls,
		TouchedFiles:  touchedFiles,
	}
	if res.AssistantText == "" {
		res.AssistantText = res.RawOutput
	}

	if scopeReq != "" {
		return res, fmt.Errorf("%w: %s", ErrScopeExpansion, scopeReq)
	}
	if cause := context.Cause(workerCtx); cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
		return res, cause
	}
	if waitErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if req.Timeout > 0 {
				return res, fmt.Errorf("%s timeout after %s: %w", c.AdapterName, req.Timeout, ctx.Err())
			}
			return res, fmt.Errorf("%s timeout: %w", c.AdapterName, ctx.Err())
		}
		if lastModelErr != "" {
			return res, fmt.Errorf("%s failed: %s", c.AdapterName, lastModelErr)
		}
		return res, fmt.Errorf("%s exited with error: %w", c.AdapterName, waitErr)
	}
	if lastModelErr != "" {
		return res, fmt.Errorf("%s model error: %s", c.AdapterName, lastModelErr)
	}
	return res, nil
}

// ParsedOutputEvent is the normalized representation of one JSONL line from any CLI runner.
type ParsedOutputEvent struct {
	Text      string
	ToolName  string
	FilePath  string
	Milestone string
	ModelErr  string
}

var (
	defaultTextPaths  = []string{"text", "content", "result", "delta", "message.content", "part.text", "data.text", "delta.text"}
	defaultToolPaths  = []string{"tool", "toolName", "tool_name", "name", "part.tool", "tool_use.name", "call.tool", "item.name"}
	defaultFilePaths  = []string{"file", "path", "file_path", "target_file", "input.file_path", "input.path", "args.path", "arguments.path"}
	defaultErrorPaths = []string{"error.message", "error", "err", "message.error"}
)

// ParseStructuredJSONLine parses a JSONL line using an optional OutputParserSpec (or built-in fallback paths)
// and normalizes assistant text, tool calls, touched file paths, errors, and token usage.
func ParseStructuredJSONLine(line []byte, spec *OutputParserSpec, usage *UsageMetrics) ParsedOutputEvent {
	var ev ParsedOutputEvent
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ev
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return ev
	}

	textPaths, toolPaths, filePaths, errorPaths := defaultTextPaths, defaultToolPaths, defaultFilePaths, defaultErrorPaths
	usagePath := "usage"
	if spec != nil {
		if len(spec.TextPaths) > 0 {
			textPaths = spec.TextPaths
		}
		if len(spec.ToolPaths) > 0 {
			toolPaths = spec.ToolPaths
		}
		if len(spec.FilePaths) > 0 {
			filePaths = spec.FilePaths
		}
		if len(spec.ErrorPaths) > 0 {
			errorPaths = spec.ErrorPaths
		}
		if strings.TrimSpace(spec.UsagePath) != "" {
			usagePath = strings.TrimSpace(spec.UsagePath)
		}
	}

	for _, p := range errorPaths {
		if val, ok := lookupJSONPath(obj, p); ok {
			if msg := extractStringFromAny(val); msg != "" {
				ev.ModelErr = msg
				break
			}
		}
	}

	if usage != nil {
		var usageObj map[string]any
		for _, up := range []string{usagePath, "message.usage", "stats.usage"} {
			if v, ok := lookupJSONPath(obj, up); ok {
				if m, ok := v.(map[string]any); ok {
					usageObj = m
					break
				}
			}
		}
		if usageObj != nil {
			usage.Input += int64FromAny(usageObj["input_tokens"]) + int64FromAny(usageObj["input"])
			usage.Output += int64FromAny(usageObj["output_tokens"]) + int64FromAny(usageObj["output"])
			usage.CacheRead += int64FromAny(usageObj["cache_read_input_tokens"]) + int64FromAny(usageObj["cacheRead"]) + int64FromAny(usageObj["cache_read"])
			usage.CacheWrite += int64FromAny(usageObj["cache_creation_input_tokens"]) + int64FromAny(usageObj["cacheWrite"]) + int64FromAny(usageObj["cache_write"])
			if cache, ok := usageObj["cache"].(map[string]any); ok {
				usage.CacheRead += int64FromAny(cache["read"])
				usage.CacheWrite += int64FromAny(cache["write"])
			}
		}
	}

	for _, p := range textPaths {
		if val, ok := lookupJSONPath(obj, p); ok {
			if txt := extractTextFromAny(val); txt != "" {
				ev.Text = txt
				break
			}
		}
	}

	for _, p := range toolPaths {
		if val, ok := lookupJSONPath(obj, p); ok {
			if tool := extractStringFromAny(val); tool != "" {
				ev.ToolName = tool
				break
			}
		}
	}
	for _, p := range filePaths {
		if val, ok := lookupJSONPath(obj, p); ok {
			if fp := extractStringFromAny(val); fp != "" {
				ev.FilePath = fp
				break
			}
		}
	}

	if ev.ToolName == "" {
		if msg, ok := obj["message"].(map[string]any); ok {
			if arr, ok := msg["content"].([]any); ok {
				for _, item := range arr {
					part, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if pt, _ := part["type"].(string); pt == "tool_use" {
						if name, _ := part["name"].(string); name != "" {
							ev.ToolName = name
							if inp, ok := part["input"].(map[string]any); ok && ev.FilePath == "" {
								for _, fk := range []string{"file_path", "path", "target_file"} {
									if fp, _ := inp[fk].(string); fp != "" {
										ev.FilePath = fp
										break
									}
								}
							}
							break
						}
					}
				}
			}
		}
	}

	if ev.ToolName != "" {
		if ev.FilePath != "" {
			ev.Milestone = fmt.Sprintf("tool:%s %s", ev.ToolName, filepath.Base(ev.FilePath))
		} else {
			ev.Milestone = "tool:" + ev.ToolName
		}
	} else if typ, ok := obj["type"].(string); ok && typ != "" {
		if name, ok := obj["name"].(string); ok && name != "" {
			ev.Milestone = typ + " " + name
		}
	}
	return ev
}

func parseGenericJSONLine(line []byte, usage *UsageMetrics) (text, milestone, modelErr string) {
	ev := ParseStructuredJSONLine(line, nil, usage)
	return ev.Text, ev.Milestone, ev.ModelErr
}

func lookupJSONPath(obj map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ".")
	var cur any = obj
	for _, part := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		val, exists := m[part]
		if !exists || val == nil {
			return nil, false
		}
		cur = val
	}
	return cur, true
}

func extractStringFromAny(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case map[string]any:
		if msg, ok := x["message"].(string); ok {
			return strings.TrimSpace(msg)
		}
	}
	return ""
}

func extractTextFromAny(v any) string {
	switch x := v.(type) {
	case string:
		if strings.TrimSpace(x) != "" {
			return x
		}
	case []any:
		var sb strings.Builder
		for _, item := range x {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := part["type"].(string); t == "" || t == "text" {
				if txt, _ := part["text"].(string); txt != "" {
					sb.WriteString(txt)
				}
			}
		}
		return sb.String()
	}
	return ""
}

func int64FromAny(v any) int64 {
	if f, ok := v.(float64); ok {
		return int64(f)
	}
	return 0
}

var allowedWorkerEnvExact = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"TERM": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TZ": true,
	"TMPDIR": true, "TMP": true, "TEMP": true,
	"GOPATH": true, "GOROOT": true, "GOMODCACHE": true, "GOCACHE": true, "GOTOOLCHAIN": true, "CGO_ENABLED": true,
	"CARGO_HOME": true, "RUSTUP_HOME": true,
	"NPM_CONFIG_CACHE": true, "PNPM_HOME": true, "NODE_OPTIONS": true,
	"UV_CACHE_DIR": true, "PIP_CACHE_DIR": true, "VIRTUAL_ENV": true,
	"XDG_CACHE_HOME": true, "XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "no_proxy": true,
	"ANTHROPIC_API_KEY": true, "OPENAI_API_KEY": true, "GEMINI_API_KEY": true,
	"GOOGLE_API_KEY": true, "OPENROUTER_API_KEY": true, "GROQ_API_KEY": true,
	"MISTRAL_API_KEY": true, "XAI_API_KEY": true, "DEEPSEEK_API_KEY": true,
	"PI_CODING_AGENT_DIR": true,
	"TOGETHER_API_KEY":    true, "OLLAMA_HOST": true,
	"COLORTERM": true, "NO_COLOR": true, "CI": true,
}

var deniedWorkerEnvExact = map[string]bool{
	"DATABASE_URL": true, "DIRECT_URL": true, "REDIS_URL": true,
	"GITHUB_TOKEN": true, "GH_TOKEN": true, "GITLAB_TOKEN": true,
	"NPM_TOKEN": true, "PYPI_API_TOKEN": true, "DOCKER_PASSWORD": true,
	"PRIVATE_KEY": true, "SSH_AUTH_SOCK": true,
}

var deniedWorkerEnvPrefixes = []string{
	"AWS_", "AZURE_", "GCP_", "GOOGLE_APPLICATION_CREDENTIALS", "KUBE", "STRIPE_", "TWILIO_", "SENDGRID_", "SUPABASE_", "VERCEL_", "NETLIFY_",
}

var deniedWorkerEnvSuffixes = []string{
	"_SECRET", "_PASSWORD", "_PASSWD", "_PRIVATE_KEY", "_SESSION_KEY", "_MASTER_KEY", "_ACCESS_KEY", "_SECRET_KEY",
}

// SanitizeWorkerEnv filters host environment variables using an explicit allowlist/denylist
// and injects AGY_RULES_EXCLUDE / AGY_RULES_FORCE_INLINE when provided.
func SanitizeWorkerEnv(env []string, excludeRules, forceInlineRules []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, entry := range env {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		key := entry[:eq]
		upper := strings.ToUpper(key)
		if upper == "AGY_RULES_EXCLUDE" || upper == "AGY_RULES_FORCE_INLINE" {
			continue
		}
		if deniedWorkerEnvExact[upper] {
			continue
		}
		denied := false
		for _, p := range deniedWorkerEnvPrefixes {
			if strings.HasPrefix(upper, p) {
				denied = true
				break
			}
		}
		if denied {
			continue
		}
		for _, s := range deniedWorkerEnvSuffixes {
			if strings.HasSuffix(upper, s) {
				denied = true
				break
			}
		}
		if denied {
			continue
		}
		if allowedWorkerEnvExact[key] || allowedWorkerEnvExact[upper] ||
			strings.HasPrefix(upper, "GO") || strings.HasPrefix(upper, "CGO_") ||
			strings.HasPrefix(upper, "NODE_") || strings.HasPrefix(upper, "NPM_") ||
			strings.HasPrefix(upper, "PNPM_") || strings.HasPrefix(upper, "YARN_") || strings.HasPrefix(upper, "BUN_") ||
			strings.HasPrefix(upper, "CARGO_") || strings.HasPrefix(upper, "RUSTUP_") ||
			strings.HasPrefix(upper, "PIP_") || strings.HasPrefix(upper, "UV_") ||
			strings.HasPrefix(upper, "VIRTUAL_ENV") || strings.HasPrefix(upper, "PYTHONPATH") || strings.HasPrefix(upper, "PYENV_") ||
			strings.HasPrefix(upper, "PI_") || strings.HasPrefix(upper, "AGY_") ||
			strings.HasPrefix(upper, "LC_") || strings.HasPrefix(upper, "XDG_") {
			out = append(out, entry)
		}
	}
	if excludeRules != nil {
		out = append(out, "AGY_RULES_EXCLUDE="+strings.Join(excludeRules, ","))
	}
	if forceInlineRules != nil {
		out = append(out, "AGY_RULES_FORCE_INLINE="+strings.Join(forceInlineRules, ","))
	}
	return MergeWorkerEnv(out, nil)
}

// MergeWorkerEnv deduplicates environment entries by key (preserving order of first
// occurrence while keeping the latest value) and applies overrides on top.
func MergeWorkerEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	indexByKey := make(map[string]int, len(base)+len(overrides))
	for _, entry := range base {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		k := entry[:eq]
		if idx, exists := indexByKey[k]; exists {
			out[idx] = entry
			continue
		}
		indexByKey[k] = len(out)
		out = append(out, entry)
	}
	if len(overrides) > 0 {
		keys := make([]string, 0, len(overrides))
		for k := range overrides {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			entry := k + "=" + overrides[k]
			if idx, exists := indexByKey[k]; exists {
				out[idx] = entry
				continue
			}
			indexByKey[k] = len(out)
			out = append(out, entry)
		}
	}
	return out
}

// CheckSandboxAvailable verifies that the OS sandbox wrapper required for -sandbox is present.
func CheckSandboxAvailable() error {
	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("sandbox-exec"); err != nil {
			return fmt.Errorf("sandbox requested but sandbox-exec not found: %w", err)
		}
		return nil
	case "linux":
		if _, err := exec.LookPath("bwrap"); err != nil {
			return fmt.Errorf("sandbox requested but bwrap not found: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("sandbox mode is not supported on %s", runtime.GOOS)
	}
}

func resolveSandboxWriteDirs(home string, extraDirs []string) []string {
	var out []string
	for _, raw := range extraDirs {
		d := strings.TrimSpace(raw)
		if d == "" {
			continue
		}
		if strings.HasPrefix(d, "~/") {
			if home == "" {
				continue
			}
			d = filepath.Join(home, d[2:])
		} else if !filepath.IsAbs(d) {
			if home == "" {
				continue
			}
			d = filepath.Join(home, d)
		}
		out = append(out, filepath.Clean(d))
	}
	return out
}

// WrapSandboxCmd builds an exec.Cmd optionally wrapped in macOS sandbox-exec or Linux bwrap.
func WrapSandboxCmd(ctx context.Context, wtDir string, sandbox bool, name string, args ...string) (*exec.Cmd, error) {
	return WrapSandboxCmdWithWriteDirs(ctx, wtDir, sandbox, nil, name, args...)
}

// WrapSandboxCmdWithWriteDirs builds an exec.Cmd optionally wrapped in macOS sandbox-exec
// or Linux bwrap, granting write access to the worktree, shared caches, and runner-specific
// SandboxWriteDirs.
func WrapSandboxCmdWithWriteDirs(ctx context.Context, wtDir string, sandbox bool, extraWriteDirs []string, name string, args ...string) (*exec.Cmd, error) {
	if !sandbox {
		return exec.CommandContext(ctx, name, args...), nil
	}
	if err := CheckSandboxAvailable(); err != nil {
		return nil, err
	}
	resolvedWT := wtDir
	if r, err := filepath.EvalSymlinks(wtDir); err == nil {
		resolvedWT = r
	}
	home, homeErr := os.UserHomeDir()
	if homeErr != nil {
		home = ""
	}
	runnerDirs := resolveSandboxWriteDirs(home, extraWriteDirs)

	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("sandbox-exec"); err != nil {
			return nil, fmt.Errorf("sandbox requested but sandbox-exec not found: %w", err)
		}
		var sb strings.Builder
		sb.WriteString("(version 1)\n(allow default)\n(deny file-write*)\n")
		writeDirs := []string{
			resolvedWT,
			"/tmp",
			"/private/tmp",
			os.TempDir(),
		}
		if home != "" {
			writeDirs = append(writeDirs,
				filepath.Join(home, ".cache"),
				filepath.Join(home, ".npm"),
				filepath.Join(home, "Library", "Caches"),
				filepath.Join(home, "go"),
			)
		}
		writeDirs = append(writeDirs, runnerDirs...)
		if gopath := os.Getenv("GOPATH"); gopath != "" {
			writeDirs = append(writeDirs, gopath)
		}
		if gomod := os.Getenv("GOMODCACHE"); gomod != "" {
			writeDirs = append(writeDirs, gomod)
		}
		if gocache := os.Getenv("GOCACHE"); gocache != "" {
			writeDirs = append(writeDirs, gocache)
		}
		seen := make(map[string]bool, len(writeDirs))
		for _, d := range writeDirs {
			d = filepath.Clean(d)
			if d == "" || seen[d] {
				continue
			}
			seen[d] = true
			escaped := strings.ReplaceAll(d, `"`, `\"`)
			sb.WriteString(fmt.Sprintf("(allow file-write* (subpath \"%s\"))\n", escaped))
		}
		sbArgs := append([]string{"-p", sb.String(), name}, args...)
		return exec.CommandContext(ctx, "sandbox-exec", sbArgs...), nil
	case "linux":
		if _, err := exec.LookPath("bwrap"); err != nil {
			return nil, fmt.Errorf("sandbox requested but bwrap not found: %w", err)
		}
		bwrapArgs := []string{
			"--ro-bind", "/", "/",
			"--dev", "/dev",
			"--proc", "/proc",
			"--tmpfs", "/tmp",
			"--bind", resolvedWT, resolvedWT,
		}
		var bindDirs []string
		if home != "" {
			for _, sub := range []string{".cache", ".npm", "go"} {
				bindDirs = append(bindDirs, filepath.Join(home, sub))
			}
		}
		bindDirs = append(bindDirs, runnerDirs...)
		seen := make(map[string]bool, len(bindDirs))
		for _, p := range bindDirs {
			p = filepath.Clean(p)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			if _, err := os.Stat(p); err == nil {
				bwrapArgs = append(bwrapArgs, "--bind", p, p)
			}
		}
		bwrapArgs = append(bwrapArgs, "--die-with-parent", "--", name)
		bwrapArgs = append(bwrapArgs, args...)
		return exec.CommandContext(ctx, "bwrap", bwrapArgs...), nil
	default:
		return nil, fmt.Errorf("sandbox mode is not supported on %s", runtime.GOOS)
	}
}

// WrapSandboxCommand wraps a worker command in macOS sandbox-exec or Linux bwrap when sandbox is enabled.
func WrapSandboxCommand(sandbox bool, wtDir, bin string, args []string) (string, []string, error) {
	cmd, err := WrapSandboxCmd(context.Background(), wtDir, sandbox, bin, args...)
	if err != nil {
		return "", nil, err
	}
	return cmd.Path, cmd.Args[1:], nil
}

// ExtractMilestoneFromEvent extracts a compact milestone string from a pi JSONL event.
func ExtractMilestoneFromEvent(ev map[string]any) string {
	typ, _ := ev["type"].(string)
	switch typ {
	case "tool_execution_start":
		toolName, _ := ev["toolName"].(string)
		if toolName == "" {
			toolName, _ = ev["tool"].(string)
		}
		if toolName != "" {
			return fmt.Sprintf("tool:%s", toolName)
		}
	case "tool_call":
		if name, _ := ev["name"].(string); name != "" {
			return fmt.Sprintf("tool:%s", name)
		}
	case "turn_start":
		return "thinking"
	case "message_start":
		return "responding"
	}
	return ""
}

// ExtractUsageFromEvent extracts token metrics from a pi JSONL event.
func ExtractUsageFromEvent(ev map[string]any) (UsageMetrics, bool) {
	var u UsageMetrics
	var raw map[string]any
	if m, ok := ev["usage"].(map[string]any); ok {
		raw = m
	} else if msg, ok := ev["message"].(map[string]any); ok {
		if m, ok := msg["usage"].(map[string]any); ok {
			raw = m
		}
	}
	if raw == nil {
		return u, false
	}
	u.Input = anyToInt64(raw["input"]) + anyToInt64(raw["input_tokens"])
	u.Output = anyToInt64(raw["output"]) + anyToInt64(raw["output_tokens"])
	u.CacheRead = anyToInt64(raw["cacheRead"]) + anyToInt64(raw["cache_read"])
	u.CacheWrite = anyToInt64(raw["cacheWrite"]) + anyToInt64(raw["cache_write"])
	return u, true
}

// ExtractAssistantTextFromEvent extracts assistant text from a pi JSONL event.
func ExtractAssistantTextFromEvent(ev map[string]any) string {
	msg, ok := ev["message"].(map[string]any)
	if !ok {
		return ""
	}
	role, _ := msg["role"].(string)
	if role != "assistant" {
		return ""
	}
	content, ok := msg["content"].([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, item := range content {
		part, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := part["type"].(string); t == "text" {
			if txt, _ := part["text"].(string); txt != "" {
				sb.WriteString(txt)
			}
		}
	}
	return sb.String()
}

func anyToInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	default:
		return 0
	}
}

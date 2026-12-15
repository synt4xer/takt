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
	"time"
)

// UsageMetrics captures token and cost telemetry returned by a worker run.
type UsageMetrics struct {
	Input      int64   `json:"input,omitempty"`
	Output     int64   `json:"output,omitempty"`
	CacheRead  int64   `json:"cache_read,omitempty"`
	CacheWrite int64   `json:"cache_write,omitempty"`
	Cost       float64 `json:"cost,omitempty"`
}

// Add accumulates other into m.
func (m *UsageMetrics) Add(other UsageMetrics) {
	m.Input += other.Input
	m.Output += other.Output
	m.CacheRead += other.CacheRead
	m.CacheWrite += other.CacheWrite
	m.Cost += other.Cost
}

// HasData reports whether any usage metric is non-zero.
func (m UsageMetrics) HasData() bool {
	return m.Input > 0 || m.Output > 0 || m.CacheRead > 0 || m.CacheWrite > 0 || m.Cost > 0
}

// CacheHitPct returns the prompt cache hit percentage across input + cache_read tokens.
func (m UsageMetrics) CacheHitPct() float64 {
	total := m.Input + m.CacheRead
	if total <= 0 {
		return 0
	}
	return (float64(m.CacheRead) / float64(total)) * 100
}

// Summary formats a compact human-readable token & cost summary.
func (m UsageMetrics) Summary() string {
	if !m.HasData() {
		return ""
	}
	return fmt.Sprintf("in=%d out=%d cache=%.0f%% cost=$%.4f", m.Input, m.Output, m.CacheHitPct(), m.Cost)
}

// RunRequest describes a single worker or verifier invocation.
type RunRequest struct {
	TaskID     string
	WorkDir    string
	Model      string
	Thinking   string
	Prompt     string
	LogPath    string
	Timeout    time.Duration
	Sandbox    bool
	OnProgress func(milestone string)
}

// RunResult captures the output and telemetry of a worker invocation.
type RunResult struct {
	RawOutput     string
	AssistantText string
	Usage         UsageMetrics
	Duration      time.Duration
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
	r := &Registry{
		adapters: make(map[string]WorkerAdapter),
	}
	r.Register(&PiAdapter{})
	r.Register(&CommandAdapter{AdapterName: "claude", Binary: "claude", ArgsBuilder: func(req RunRequest) []string {
		args := []string{"-p", req.Prompt}
		if strings.TrimSpace(req.Model) != "" {
			args = append([]string{"--model", req.Model}, args...)
		}
		return args
	}})
	r.Register(&CommandAdapter{AdapterName: "codex", Binary: "codex", ArgsBuilder: func(req RunRequest) []string {
		args := []string{"exec", req.Prompt}
		if strings.TrimSpace(req.Model) != "" {
			args = append([]string{"--model", req.Model}, args...)
		}
		return args
	}})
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

// PiAdapter executes the default `pi` CLI with JSONL stream telemetry.
type PiAdapter struct{}

func (p *PiAdapter) Name() string { return "pi" }

func (p *PiAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	start := time.Now()
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	args := []string{
		"--mode", "json",
		"-p",
		"--no-session",
		"--tools", "read,bash,edit,write,grep,find,ls",
		"--model", req.Model,
	}
	if strings.TrimSpace(req.Thinking) != "" {
		args = append(args, "--thinking", req.Thinking)
	}
	args = append(args, req.Prompt)

	bin, finalArgs := WrapSandboxCommand(req.Sandbox, req.WorkDir, "pi", args)
	cmd := exec.CommandContext(ctx, bin, finalArgs...)
	cmd.Dir = req.WorkDir
	cmd.Env = SanitizeWorkerEnv(os.Environ(), nil, nil)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return RunResult{}, fmt.Errorf("pi stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return RunResult{}, fmt.Errorf("start pi: %w", err)
	}

	var logWriter io.WriteCloser
	if req.LogPath != "" {
		_ = os.MkdirAll(filepath.Dir(req.LogPath), 0o755)
		if f, openErr := os.Create(req.LogPath); openErr == nil {
			logWriter = f
			defer func() { _ = logWriter.Close() }()
		}
	}

	var rawBuf strings.Builder
	var lastAssistant strings.Builder
	var usage UsageMetrics

	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		rawBuf.WriteString(line)
		rawBuf.WriteByte('\n')
		if logWriter != nil {
			_, _ = io.WriteString(logWriter, line+"\n")
		}

		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if req.OnProgress != nil {
			if m := ExtractMilestoneFromEvent(ev); m != "" {
				req.OnProgress(m)
			}
		}
		if u, ok := ExtractUsageFromEvent(ev); ok {
			usage.Add(u)
		}
		if txt := ExtractAssistantTextFromEvent(ev); txt != "" {
			lastAssistant.Reset()
			lastAssistant.WriteString(txt)
		}
	}

	waitErr := cmd.Wait()
	dur := time.Since(start)
	if logWriter != nil && stderr.Len() > 0 {
		_, _ = io.WriteString(logWriter, "\n--- STDERR ---\n"+stderr.String())
	}

	res := RunResult{
		RawOutput:     rawBuf.String(),
		AssistantText: lastAssistant.String(),
		Usage:         usage,
		Duration:      dur,
	}

	if scanErr := scanner.Err(); scanErr != nil && waitErr == nil {
		return res, fmt.Errorf("read pi stdout: %w", scanErr)
	}
	if waitErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return res, fmt.Errorf("pi timed out after %s: %w", req.Timeout, ctx.Err())
		}
		return res, fmt.Errorf("pi exited with error: %w (stderr: %s)", waitErr, strings.TrimSpace(stderr.String()))
	}
	return res, nil
}

// CommandAdapter is a reusable WorkerAdapter for generic CLI agents (claude, codex, etc.).
type CommandAdapter struct {
	AdapterName string
	Binary      string
	ArgsBuilder func(req RunRequest) []string
}

func (c *CommandAdapter) Name() string { return c.AdapterName }

func (c *CommandAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	start := time.Now()
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	var args []string
	if c.ArgsBuilder != nil {
		args = c.ArgsBuilder(req)
	} else {
		args = []string{req.Prompt}
	}
	bin, finalArgs := WrapSandboxCommand(req.Sandbox, req.WorkDir, c.Binary, args)
	cmd := exec.CommandContext(ctx, bin, finalArgs...)
	cmd.Dir = req.WorkDir
	cmd.Env = SanitizeWorkerEnv(os.Environ(), nil, nil)

	out, err := cmd.CombinedOutput()
	if req.LogPath != "" {
		_ = os.MkdirAll(filepath.Dir(req.LogPath), 0o755)
		_ = os.WriteFile(req.LogPath, out, 0o644)
	}
	res := RunResult{
		RawOutput:     string(out),
		AssistantText: string(out),
		Duration:      time.Since(start),
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return res, fmt.Errorf("%s timed out after %s: %w", c.AdapterName, req.Timeout, ctx.Err())
		}
		return res, fmt.Errorf("%s exited with error: %w", c.AdapterName, err)
	}
	return res, nil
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
	return out
}

// WrapSandboxCmd builds an exec.Cmd optionally wrapped in macOS sandbox-exec or Linux bwrap.
func WrapSandboxCmd(ctx context.Context, wtDir string, sandbox bool, name string, args ...string) (*exec.Cmd, error) {
	if !sandbox {
		return exec.CommandContext(ctx, name, args...), nil
	}
	resolvedWT := wtDir
	if r, err := filepath.EvalSymlinks(wtDir); err == nil {
		resolvedWT = r
	}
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
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			writeDirs = append(writeDirs,
				filepath.Join(home, ".pi"),
				filepath.Join(home, ".cache"),
				filepath.Join(home, ".npm"),
				filepath.Join(home, "Library", "Caches"),
				filepath.Join(home, "go"),
			)
		}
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
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			for _, sub := range []string{".pi", ".cache", ".npm", "go"} {
				p := filepath.Join(home, sub)
				if _, err := os.Stat(p); err == nil {
					bwrapArgs = append(bwrapArgs, "--bind", p, p)
				}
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
func WrapSandboxCommand(sandbox bool, wtDir, bin string, args []string) (string, []string) {
	cmd, err := WrapSandboxCmd(context.Background(), wtDir, sandbox, bin, args...)
	if err != nil {
		return bin, args
	}
	return cmd.Path, cmd.Args[1:]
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

// ExtractUsageFromEvent extracts token/cost metrics from a pi JSONL event.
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
	if costMap, ok := raw["cost"].(map[string]any); ok {
		u.Cost = anyToFloat64(costMap["total"])
	} else if c := anyToFloat64(raw["totalCost"]); c > 0 {
		u.Cost = c
	} else if c := anyToFloat64(raw["cost"]); c > 0 {
		u.Cost = c
	}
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

func anyToFloat64(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int64:
		return float64(n)
	case int:
		return float64(n)
	default:
		return 0
	}
}

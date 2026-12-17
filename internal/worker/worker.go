package worker

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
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
	TaskID           string
	WorkDir          string
	Model            string
	Thinking         string
	Prompt           string
	LogPath          string
	Timeout          time.Duration
	IdleTimeout      time.Duration
	KillGrace        time.Duration
	Sandbox          bool
	Env              []string
	ExcludeRules     []string
	ForceInlineRules []string
	AuditMode        bool
	Attempt          int
	MaxAttempts      int
	OnProgress       func(milestone string)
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

func (p *PiAdapter) Name() string         { return "pi" }
func (p *PiAdapter) BinaryName() string   { return "pi" }
func (p *PiAdapter) ToolGuidance() string { return strings.TrimSpace(piRunnerSpec().ToolGuidance) }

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
		ToolGuidance:     "Prefer native file tools (read, edit, write, grep, find, ls) with relative paths from . over shell commands when inspecting or editing files.",
	}
}

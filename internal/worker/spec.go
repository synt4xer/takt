package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	PromptModeArg   = "arg"
	PromptModeStdin = "stdin"

	// LargePromptStdinThreshold is the prompt byte length above which stdin-capable
	// runners automatically switch from CLI argument passing to stdin to avoid OS ARG_MAX.
	LargePromptStdinThreshold = 64 * 1024

	OutputFormatText      = "text"
	OutputFormatJSONLines = "json_lines"
	OutputFormatPiJSONL   = "pi_jsonl"
)

// OutputParserSpec configures structured JSON field extraction (dot-paths) for custom or built-in runners.
type OutputParserSpec struct {
	TextPaths  []string `json:"text_paths,omitempty"`
	ToolPaths  []string `json:"tool_paths,omitempty"`
	FilePaths  []string `json:"file_paths,omitempty"`
	ErrorPaths []string `json:"error_paths,omitempty"`
	UsagePath  string   `json:"usage_path,omitempty"`
}

// RunnerSpec declaratively describes how takt invokes an arbitrary CLI coding agent.
type RunnerSpec struct {
	Binary           string            `json:"binary"`
	Args             []string          `json:"args,omitempty"`
	ModelArgs        []string          `json:"model_args,omitempty"`
	ThinkingArgs     []string          `json:"thinking_args,omitempty"`
	PromptMode       string            `json:"prompt_mode,omitempty"`
	OutputFormat     string            `json:"output_format,omitempty"`
	OutputParser     *OutputParserSpec `json:"output_parser,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
	EnvAllow         []string          `json:"env_allow,omitempty"`
	AuditArgs        []string          `json:"audit_args,omitempty"`
	SandboxWriteDirs []string          `json:"sandbox_write_dirs,omitempty"`
	StdinFallback    bool              `json:"stdin_fallback,omitempty"`
	StdinArgs        []string          `json:"stdin_args,omitempty"`
	ToolGuidance     string            `json:"tool_guidance,omitempty"`
}

// BinaryProvider is optionally implemented by WorkerAdapters backed by a CLI binary.
type BinaryProvider interface {
	BinaryName() string
}

// ToolGuidanceProvider is optionally implemented by WorkerAdapters to supply
// runner-specific tool guidance for the static prompt prefix.
type ToolGuidanceProvider interface {
	ToolGuidance() string
}

var (
	structuredTextPaths = []string{
		"text", "content", "result", "delta", "message.content", "part.text",
		"data.text", "delta.text", "data.content", "item.text",
	}
	structuredToolPaths = []string{
		"tool", "toolName", "tool_name", "name", "part.tool", "part.name",
		"part.tool_name", "tool_use.name", "call.tool", "item.name", "item.tool",
		"item.tool_name", "data.tool", "data.toolName", "data.tool_name",
		"data.name", "message.tool",
	}
	structuredFilePaths = []string{
		"file", "path", "file_path", "filePath", "target_file", "input.file_path", "input.filePath", "input.path",
		"args.path", "args.filePath", "arguments.path", "arguments.filePath", "part.state.input.file_path",
		"part.state.input.filePath", "part.state.input.path", "part.input.file_path", "part.input.filePath",
		"part.input.path", "item.path", "item.file_path", "item.filePath", "data.path", "data.file_path",
		"data.filePath", "data.arguments.path", "data.arguments.file_path", "data.arguments.filePath",
	}
	structuredErrorPaths = []string{
		"error.message", "error", "err", "message.error", "part.error",
		"item.error", "data.error",
	}
)

// newStructuredParser builds a fresh OutputParserSpec shared by built-in JSONL presets.
func newStructuredParser(usagePath string) *OutputParserSpec {
	if strings.TrimSpace(usagePath) == "" {
		usagePath = "usage"
	}
	return &OutputParserSpec{
		TextPaths:  append([]string(nil), structuredTextPaths...),
		ToolPaths:  append([]string(nil), structuredToolPaths...),
		FilePaths:  append([]string(nil), structuredFilePaths...),
		ErrorPaths: append([]string(nil), structuredErrorPaths...),
		UsagePath:  usagePath,
	}
}

// DefaultRunnerSpecs returns built-in declarative CLI runner presets.
func DefaultRunnerSpecs() map[string]RunnerSpec {
	return map[string]RunnerSpec{
		"opencode": {
			Binary:           "opencode",
			Args:             []string{"run", "--auto", "--format", "json"},
			ModelArgs:        []string{"--model", "{{model}}"},
			ThinkingArgs:     []string{"--variant", "{{thinking}}"},
			PromptMode:       PromptModeArg,
			OutputFormat:     OutputFormatJSONLines,
			OutputParser:     newStructuredParser("part.tokens"),
			SandboxWriteDirs: []string{".opencode", ".config/opencode", ".local/share/opencode"},
			StdinFallback:    true,
			// opencode has no dedicated --no-tools flag; the built-in plan agent is read-only
			// and omits --auto so mutations are never auto-approved during audits.
			AuditArgs: []string{"run", "--format", "json", "--agent", "plan"},
		},
		"commandcode": {
			Binary:           "cmd",
			Args:             []string{"-p", "{{prompt}}", "--skip-onboarding", "--verbose", "--output-format", "json"},
			ModelArgs:        []string{"--model", "{{model}}"},
			ThinkingArgs:     []string{"--reasoning-effort", "{{thinking}}"},
			PromptMode:       PromptModeArg,
			OutputFormat:     OutputFormatJSONLines,
			OutputParser:     newStructuredParser("usage"),
			SandboxWriteDirs: []string{".commandcode", ".config/commandcode"},
			StdinFallback:    true,
			// --plan starts Command Code in read-only exploration mode.
			AuditArgs: []string{"-p", "{{prompt}}", "--skip-onboarding", "--output-format", "json", "--plan"},
		},
		"kiro": {
			Binary:           "kiro-cli",
			Args:             []string{"chat", "--no-interactive", "--v3", "--output-format", "stream-json", "--trust-all-tools"},
			ThinkingArgs:     []string{"--reasoning-effort", "{{thinking}}"},
			PromptMode:       PromptModeArg,
			EnvAllow:         []string{"KIRO_API_KEY"},
			OutputFormat:     OutputFormatJSONLines,
			OutputParser:     newStructuredParser("usage"),
			SandboxWriteDirs: []string{".kiro", ".config/kiro", ".local/share/kiro"},
			StdinFallback:    true,
			// kiro-cli lacks a dedicated --no-tools flag; an empty --trust-tools list keeps
			// every tool untrusted so non-interactive audits cannot modify the worktree.
			AuditArgs: []string{"chat", "--no-interactive", "--v3", "--output-format", "stream-json", "--trust-tools="},
		},
		"kilo": {
			Binary:           "kilo",
			Args:             []string{"run", "--auto", "--format", "json"},
			ModelArgs:        []string{"--model", "{{model}}"},
			ThinkingArgs:     []string{"--variant", "{{thinking}}"},
			PromptMode:       PromptModeArg,
			OutputFormat:     OutputFormatJSONLines,
			OutputParser:     newStructuredParser("part.tokens"),
			SandboxWriteDirs: []string{".kilocode", ".config/kilo", ".local/share/kilo"},
			StdinFallback:    true,
			// kilo has no dedicated --no-tools flag; its built-in ask agent is read-only and
			// audit args omit --auto so edits and shell commands are not auto-approved.
			AuditArgs: []string{"run", "--format", "json", "--agent", "ask"},
		},
		"kilocode": {
			Binary:           "kilo",
			Args:             []string{"run", "--auto", "--format", "json"},
			ModelArgs:        []string{"--model", "{{model}}"},
			ThinkingArgs:     []string{"--variant", "{{thinking}}"},
			PromptMode:       PromptModeArg,
			OutputFormat:     OutputFormatJSONLines,
			OutputParser:     newStructuredParser("part.tokens"),
			SandboxWriteDirs: []string{".kilocode", ".config/kilo", ".local/share/kilo"},
			StdinFallback:    true,
			// kilo has no dedicated --no-tools flag; its built-in ask agent is read-only and
			// audit args omit --auto so edits and shell commands are not auto-approved.
			AuditArgs: []string{"run", "--format", "json", "--agent", "ask"},
		},
		"cursor": {
			Binary:           "cursor-agent",
			Args:             []string{"-p", "--trust", "--force", "--output-format", "stream-json"},
			ModelArgs:        []string{"--model", "{{model}}"},
			ThinkingArgs:     []string{"--reasoning-effort", "{{thinking}}"},
			PromptMode:       PromptModeArg,
			OutputFormat:     OutputFormatJSONLines,
			OutputParser:     newStructuredParser("usage"),
			SandboxWriteDirs: []string{".cursor", ".config/Cursor"},
			StdinFallback:    true,
			// --mode=ask is Cursor's read-only mode and --force is intentionally omitted.
			AuditArgs: []string{"-p", "--trust", "--mode=ask", "--output-format", "stream-json"},
		},
		"claude": {
			Binary:           "claude",
			Args:             []string{"-p", "{{prompt}}", "--output-format", "stream-json", "--verbose", "--permission-mode", "acceptEdits"},
			ModelArgs:        []string{"--model", "{{model}}"},
			ThinkingArgs:     []string{"--effort", "{{thinking}}"},
			PromptMode:       PromptModeArg,
			OutputFormat:     OutputFormatJSONLines,
			OutputParser:     newStructuredParser("message.usage"),
			SandboxWriteDirs: []string{".claude", ".claude.json"},
			StdinFallback:    true,
			// plan permission mode restricts Claude to read-only exploration.
			AuditArgs: []string{"-p", "{{prompt}}", "--output-format", "stream-json", "--verbose", "--permission-mode", "plan"},
		},
		"codex": {
			Binary:           "codex",
			Args:             []string{"exec", "--json", "{{prompt}}", "--full-auto"},
			ModelArgs:        []string{"--model", "{{model}}"},
			ThinkingArgs:     []string{"-c", "model_reasoning_effort={{thinking}}"},
			PromptMode:       PromptModeArg,
			OutputFormat:     OutputFormatJSONLines,
			OutputParser:     newStructuredParser("usage"),
			SandboxWriteDirs: []string{".codex"},
			StdinFallback:    true,
			StdinArgs:        []string{"-"},
			// Codex read-only sandbox forbids filesystem writes during audits.
			AuditArgs: []string{"exec", "--json", "--sandbox", "read-only", "{{prompt}}"},
		},
		"copilot": {
			Binary:           "copilot",
			Args:             []string{"-p", "{{prompt}}", "--allow-all-tools", "--output-format", "json"},
			ModelArgs:        []string{"--model", "{{model}}"},
			ThinkingArgs:     []string{"--reasoning-effort", "{{thinking}}"},
			PromptMode:       PromptModeArg,
			OutputFormat:     OutputFormatJSONLines,
			OutputParser:     newStructuredParser("usage"),
			EnvAllow:         []string{"COPILOT_GITHUB_TOKEN"},
			SandboxWriteDirs: []string{".copilot", ".config/github-copilot"},
			// copilot -p requires a prompt argument and ignores stdin when -p is present,
			// so StdinFallback stays disabled.
			// copilot lacks a single --no-tools/read-only flag; allow only read and deny writes/shell.
			AuditArgs: []string{"-p", "{{prompt}}", "--output-format", "json", "--allow-tool=read", "--deny-tool=write", "--deny-tool=shell"},
		},
		"github-copilot": {
			Binary:           "copilot",
			Args:             []string{"-p", "{{prompt}}", "--allow-all-tools", "--output-format", "json"},
			ModelArgs:        []string{"--model", "{{model}}"},
			ThinkingArgs:     []string{"--reasoning-effort", "{{thinking}}"},
			PromptMode:       PromptModeArg,
			OutputFormat:     OutputFormatJSONLines,
			OutputParser:     newStructuredParser("usage"),
			EnvAllow:         []string{"COPILOT_GITHUB_TOKEN"},
			SandboxWriteDirs: []string{".copilot", ".config/github-copilot"},
			// copilot -p requires a prompt argument and ignores stdin when -p is present,
			// so StdinFallback stays disabled.
			// copilot lacks a single --no-tools/read-only flag; allow only read and deny writes/shell.
			AuditArgs: []string{"-p", "{{prompt}}", "--output-format", "json", "--allow-tool=read", "--deny-tool=write", "--deny-tool=shell"},
		},
	}
}

// LoadUserRunnerSpecs loads user-level runner definitions from $TAKT_RUNNERS_CONFIG
// or ~/.config/takt/runners.json if present. Missing files return nil, nil.
func LoadUserRunnerSpecs() (map[string]RunnerSpec, error) {
	cfgPath := strings.TrimSpace(os.Getenv("TAKT_RUNNERS_CONFIG"))
	if cfgPath == "" {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return nil, nil
		}
		cfgPath = filepath.Join(home, ".config", "takt", "runners.json")
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read user runners config %q: %w", cfgPath, err)
	}
	var specs map[string]RunnerSpec
	if err := json.Unmarshal(data, &specs); err != nil {
		return nil, fmt.Errorf("parse user runners config %q: %w", cfgPath, err)
	}
	return specs, nil
}

// BuildArgs renders CLI arguments from RunnerSpec templates for the given RunRequest.
// Returns the expanded argument slice and whether prompt should be sent via stdin.
func (s RunnerSpec) BuildArgs(req RunRequest, forAudit bool) ([]string, bool) {
	base := s.Args
	if forAudit && len(s.AuditArgs) > 0 {
		base = s.AuditArgs
	}
	useStdin := strings.EqualFold(strings.TrimSpace(s.PromptMode), PromptModeStdin)
	if !useStdin && s.StdinFallback && len(req.Prompt) > LargePromptStdinThreshold {
		useStdin = true
	}

	replacer := strings.NewReplacer(
		"{{prompt}}", req.Prompt,
		"{{model}}", req.Model,
		"{{thinking}}", req.Thinking,
		"{{workdir}}", req.WorkDir,
		"{{task_id}}", req.TaskID,
	)

	var args []string
	promptPlaced := false
	appendTokens := func(tokens []string) {
		for _, tok := range tokens {
			if strings.Contains(tok, "{{prompt}}") {
				if useStdin {
					// Drop a preceding `-p` prompt flag together with its value token so
					// stdin fallback never leaves `-p` to consume the following flag.
					if len(args) > 0 && args[len(args)-1] == "-p" {
						args = args[:len(args)-1]
					}
					continue
				}
				promptPlaced = true
			}
			args = append(args, replacer.Replace(tok))
		}
	}
	appendTokens(base)
	if strings.TrimSpace(req.Model) != "" {
		appendTokens(s.ModelArgs)
	}
	if strings.TrimSpace(req.Thinking) != "" {
		appendTokens(s.ThinkingArgs)
	}

	if useStdin && len(s.StdinArgs) > 0 {
		args = append(args, s.StdinArgs...)
	} else if !useStdin && !promptPlaced && req.Prompt != "" {
		args = append(args, req.Prompt)
	}
	return args, useStdin
}

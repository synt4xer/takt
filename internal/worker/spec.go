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
	Binary       string            `json:"binary"`
	Args         []string          `json:"args,omitempty"`
	ModelArgs    []string          `json:"model_args,omitempty"`
	ThinkingArgs []string          `json:"thinking_args,omitempty"`
	PromptMode   string            `json:"prompt_mode,omitempty"`
	OutputFormat string            `json:"output_format,omitempty"`
	OutputParser *OutputParserSpec `json:"output_parser,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	EnvAllow     []string          `json:"env_allow,omitempty"`
	AuditArgs    []string          `json:"audit_args,omitempty"`
}

// BinaryProvider is optionally implemented by WorkerAdapters backed by a CLI binary.
type BinaryProvider interface {
	BinaryName() string
}

// DefaultRunnerSpecs returns built-in declarative CLI runner presets.
func DefaultRunnerSpecs() map[string]RunnerSpec {
	return map[string]RunnerSpec{
		"opencode": {
			Binary:       "opencode",
			Args:         []string{"run", "--auto"},
			ModelArgs:    []string{"--model", "{{model}}"},
			PromptMode:   PromptModeArg,
			OutputFormat: OutputFormatText,
		},
		"commandcode": {
			Binary:       "cmd",
			Args:         []string{"-p", "{{prompt}}", "--skip-onboarding", "--verbose"},
			ModelArgs:    []string{"--model", "{{model}}"},
			PromptMode:   PromptModeArg,
			OutputFormat: OutputFormatText,
		},
		"kiro": {
			Binary:       "kiro-cli",
			Args:         []string{"chat", "--no-interactive"},
			PromptMode:   PromptModeArg,
			EnvAllow:     []string{"KIRO_API_KEY"},
			OutputFormat: OutputFormatText,
		},
		"kilo": {
			Binary:       "kilo",
			Args:         []string{"run", "--auto"},
			ModelArgs:    []string{"--model", "{{model}}"},
			PromptMode:   PromptModeArg,
			OutputFormat: OutputFormatText,
		},
		"kilocode": {
			Binary:       "kilo",
			Args:         []string{"run", "--auto"},
			ModelArgs:    []string{"--model", "{{model}}"},
			PromptMode:   PromptModeArg,
			OutputFormat: OutputFormatText,
		},
		"cursor": {
			Binary:       "cursor-agent",
			Args:         []string{"-p", "--trust", "--force"},
			ModelArgs:    []string{"--model", "{{model}}"},
			PromptMode:   PromptModeArg,
			OutputFormat: OutputFormatText,
			AuditArgs:    []string{"-p", "--trust", "--mode=ask"},
		},
		"claude": {
			Binary:       "claude",
			Args:         []string{"-p", "{{prompt}}"},
			ModelArgs:    []string{"--model", "{{model}}"},
			PromptMode:   PromptModeArg,
			OutputFormat: OutputFormatText,
		},
		"codex": {
			Binary:       "codex",
			Args:         []string{"exec", "{{prompt}}"},
			ModelArgs:    []string{"--model", "{{model}}"},
			PromptMode:   PromptModeArg,
			OutputFormat: OutputFormatText,
		},
		"copilot": {
			Binary:       "copilot",
			Args:         []string{"-p", "{{prompt}}", "--allow-all-tools"},
			ModelArgs:    []string{"--model", "{{model}}"},
			PromptMode:   PromptModeArg,
			OutputFormat: OutputFormatText,
			EnvAllow:     []string{"COPILOT_GITHUB_TOKEN"},
		},
		"github-copilot": {
			Binary:       "copilot",
			Args:         []string{"-p", "{{prompt}}", "--allow-all-tools"},
			ModelArgs:    []string{"--model", "{{model}}"},
			PromptMode:   PromptModeArg,
			OutputFormat: OutputFormatText,
			EnvAllow:     []string{"COPILOT_GITHUB_TOKEN"},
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
	replacer := strings.NewReplacer(
		"{{prompt}}", req.Prompt,
		"{{model}}", req.Model,
		"{{thinking}}", req.Thinking,
		"{{workdir}}", req.WorkDir,
		"{{task_id}}", req.TaskID,
	)

	var args []string
	promptPlaced := false
	for _, tok := range base {
		if strings.Contains(tok, "{{prompt}}") {
			promptPlaced = true
		}
		args = append(args, replacer.Replace(tok))
	}
	if strings.TrimSpace(req.Model) != "" {
		for _, tok := range s.ModelArgs {
			if strings.Contains(tok, "{{prompt}}") {
				promptPlaced = true
			}
			args = append(args, replacer.Replace(tok))
		}
	}
	if strings.TrimSpace(req.Thinking) != "" {
		for _, tok := range s.ThinkingArgs {
			if strings.Contains(tok, "{{prompt}}") {
				promptPlaced = true
			}
			args = append(args, replacer.Replace(tok))
		}
	}

	useStdin := strings.EqualFold(strings.TrimSpace(s.PromptMode), PromptModeStdin)
	if !useStdin && !promptPlaced && req.Prompt != "" {
		args = append(args, req.Prompt)
	}
	return args, useStdin
}

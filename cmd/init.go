package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

type initOptions struct {
	runner string
	force  bool
}

type initDeps struct {
	getwd         func() (string, error)
	lookPath      func(string) (string, error)
	buildRegistry func(repoRoot string) (*worker.Registry, error)
}

func defaultInitDeps() initDeps {
	return initDeps{
		getwd:         os.Getwd,
		lookPath:      exec.LookPath,
		buildRegistry: buildWorkerRegistry,
	}
}

func newInitCmd() *cobra.Command {
	var opts initOptions
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Detect installed runners and project checks, then write .agents/orchestrator.json",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("runner") {
				opts.runner = strings.TrimSpace(opts.runner)
			}
			return runInit(cmd.OutOrStdout(), opts)
		},
	}
	cmd.Flags().StringVar(&opts.runner, "runner", "", "Runner to record in orchestrator.json (default: auto-detect installed)")
	cmd.Flags().BoolVar(&opts.force, "force", false, "Overwrite existing runner/check settings in orchestrator.json")
	return cmd
}

func runInit(out io.Writer, opts initOptions) error {
	return runInitWithDeps(out, opts, defaultInitDeps())
}

func runInitWithDeps(out io.Writer, opts initOptions, deps initDeps) error {
	if deps.getwd == nil {
		deps.getwd = os.Getwd
	}
	if deps.lookPath == nil {
		deps.lookPath = exec.LookPath
	}
	if deps.buildRegistry == nil {
		deps.buildRegistry = buildWorkerRegistry
	}
	repoRoot, err := deps.getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	registry, err := deps.buildRegistry(repoRoot)
	if err != nil {
		return err
	}
	installed := detectInstalledRunners(registry, deps.lookPath)
	runner := strings.TrimSpace(opts.runner)
	if runner == "" && len(installed) > 0 {
		runner = installed[0]
	}

	lang, waveChecks, finalChecks := detectProjectChecks(repoRoot)

	cfgPath := filepath.Join(repoRoot, ".agents", "orchestrator.json")
	var cfg plan.RepoConfig
	if existing, err := plan.LoadRepoConfig(repoRoot); err == nil && existing != nil {
		cfg = *existing
	} else if err != nil {
		return err
	}
	if runner != "" && (opts.force || strings.TrimSpace(cfg.Runner) == "") {
		cfg.Runner = runner
	}
	if opts.force || len(cfg.WaveChecks) == 0 {
		cfg.WaveChecks = waveChecks
	}
	if opts.force || len(cfg.FinalChecks) == 0 {
		cfg.FinalChecks = finalChecks
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(cfgPath, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %q: %w", cfgPath, err)
	}

	if err := ensureGitIgnored(repoRoot, ".worktrees/", ".takt/"); err != nil {
		return err
	}

	if runner != "" {
		fmt.Fprintf(out, "[INIT] runner=%s installed=%s\n", runner, strings.Join(installed, ","))
	} else {
		fmt.Fprintf(out, "[INIT] no installed runner found (tried %s); set runner in %s or install pi\n", strings.Join(builtinRunnerPreference(), ","), cfgPath)
	}
	fmt.Fprintf(out, "[INIT] language=%s wave_checks=%v final_checks=%v\n", lang, waveChecks, finalChecks)
	fmt.Fprintf(out, "[INIT] wrote %s\n", cfgPath)
	return nil
}

// builtinRunnerPreference orders built-in runners for auto-detection.
func builtinRunnerPreference() []string {
	return []string{"pi", "opencode", "claude", "codex", "cursor", "copilot", "kiro", "kilo", "commandcode"}
}

func builtinRunnerBinary(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "pi" {
		return "pi"
	}
	if spec, ok := worker.DefaultRunnerSpecs()[name]; ok {
		return strings.TrimSpace(spec.Binary)
	}
	return ""
}

// detectInstalledRunners returns installed built-in runner names, preferred first.
func detectInstalledRunners(registry *worker.Registry, lookPath func(string) (string, error)) []string {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if registry == nil {
		registry = worker.NewRegistry()
	}
	rank := make(map[string]int)
	for i, n := range builtinRunnerPreference() {
		rank[n] = i
	}
	var names []string
	for _, n := range registry.Names() {
		key := strings.ToLower(strings.TrimSpace(n))
		if _, ok := rank[key]; !ok {
			continue
		}
		names = append(names, key)
	}
	sort.Slice(names, func(i, j int) bool {
		if rank[names[i]] != rank[names[j]] {
			return rank[names[i]] < rank[names[j]]
		}
		return names[i] < names[j]
	})
	seenBin := make(map[string]bool)
	var installed []string
	for _, n := range names {
		bin := builtinRunnerBinary(n)
		if bin == "" {
			continue
		}
		if _, err := lookPath(bin); err != nil {
			continue
		}
		if seenBin[bin] {
			continue
		}
		seenBin[bin] = true
		installed = append(installed, n)
	}
	return installed
}

// detectProjectChecks infers wave/final checks from project marker files.
func detectProjectChecks(repoRoot string) (lang string, waveChecks, finalChecks []string) {
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(repoRoot, name))
		return err == nil
	}
	switch {
	case exists("go.mod"):
		return "go", []string{"go vet ./..."}, []string{"go test ./..."}
	case exists("package.json"):
		runner := "npm"
		switch {
		case exists("pnpm-lock.yaml"):
			runner = "pnpm"
		case exists("yarn.lock"):
			runner = "yarn"
		case exists("bun.lockb"):
			runner = "bun"
		}
		return "node", []string{runner + " run check"}, []string{runner + " test"}
	case exists("pyproject.toml"):
		return "python", []string{"python -m compileall -q ."}, []string{"pytest -q"}
	case exists("Cargo.toml"):
		return "rust", []string{"cargo check"}, []string{"cargo test"}
	default:
		return "unknown", nil, nil
	}
}

// ensureGitIgnored appends missing entries to .gitignore unless already ignored.
func ensureGitIgnored(repoRoot string, entries ...string) error {
	var missing []string
	for _, e := range entries {
		if err := vcs.GitRun(repoRoot, "check-ignore", "-q", e); err != nil {
			missing = append(missing, e)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	gitignorePath := filepath.Join(repoRoot, ".gitignore")
	var existing string
	data, err := os.ReadFile(gitignorePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %q: %w", gitignorePath, err)
	}
	existing = string(data)
	present := make(map[string]bool)
	for _, line := range strings.Split(existing, "\n") {
		present[strings.TrimSpace(line)] = true
	}
	var toAdd []string
	for _, e := range missing {
		if !present[e] {
			toAdd = append(toAdd, e)
		}
	}
	if len(toAdd) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(existing)
	if existing != "" && !strings.HasSuffix(existing, "\n") {
		b.WriteString("\n")
	}
	for _, e := range toAdd {
		b.WriteString(e + "\n")
	}
	return os.WriteFile(gitignorePath, []byte(b.String()), 0o644)
}

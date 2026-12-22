package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/synt4xer/takt/internal/scheduler"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/worker"
)

var defaultWorkerRegistry = worker.NewRegistry()

// liveRenderer is wired from Config.Plain/Stdout TTY in runWithDeps.
var liveRenderer *ui.LiveProgressRenderer

var execLookPath = func(name string) (string, error) { return exec.LookPath(name) }

var builtinInstalledRunners = func(registry *worker.Registry) []string {
	if registry == nil {
		registry = defaultWorkerRegistry
	}
	return detectInstalledRunners(registry, execLookPath)
}

// autoDetectRunner returns cfg.Runner when set, else the first installed built-in.
func autoDetectRunner(cfg Config, registry *worker.Registry) (string, error) {
	if strings.TrimSpace(cfg.Runner) != "" {
		return strings.TrimSpace(cfg.Runner), nil
	}
	installed := builtinInstalledRunners(registry)
	if len(installed) > 0 {
		return installed[0], nil
	}
	return "", fmt.Errorf("no installed runner found (tried %s); install pi, opencode, claude, or codex, or set --runner explicitly", strings.Join(builtinRunnerPreference(), ", "))
}

// version is overridden at build time via -ldflags -X github.com/synt4xer/takt/cmd.version=...
var version = "dev"

// resolveVersion returns the explicit ldflags version, or falls back to the
// module BuildInfo version for development builds, and finally to "dev".
func resolveVersion(ldflagsVersion string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	v := strings.TrimSpace(ldflagsVersion)
	if v != "" && v != "dev" && v != "(devel)" {
		return v
	}
	if readBuildInfo != nil {
		if bi, ok := readBuildInfo(); ok && bi != nil {
			if injected := versionFromBuildSettings(bi); injected != "" {
				return injected
			}
			mv := strings.TrimSpace(bi.Main.Version)
			if mv != "" && mv != "(devel)" {
				return mv
			}
		}
	}
	if v != "" && v != "(devel)" {
		return v
	}
	return "dev"
}

// versionFromBuildSettings recovers an explicit package version injected via
// -ldflags -X that could not be applied directly to the main package symbol.
func versionFromBuildSettings(bi *debug.BuildInfo) string {
	const (
		pkgPrefix = "github.com/synt4xer/takt/cmd.version="
		xPrefix   = "-X=" + pkgPrefix
	)
	for _, s := range bi.Settings {
		if s.Key != "-ldflags" {
			continue
		}
		fields := strings.Fields(s.Value)
		for i, field := range fields {
			field = strings.Trim(field, "\"'")
			switch {
			case strings.HasPrefix(field, xPrefix):
				if v := strings.TrimSpace(strings.TrimPrefix(field, xPrefix)); v != "" {
					return v
				}
			case field == "-X" && i+1 < len(fields):
				next := strings.Trim(fields[i+1], "\"'")
				if strings.HasPrefix(next, pkgPrefix) {
					if v := strings.TrimSpace(strings.TrimPrefix(next, pkgPrefix)); v != "" {
						return v
					}
				}
			}
		}
	}
	return ""
}

// Config holds CLI flag values for takt.
type Config struct {
	PlanPath       string
	ReviewPath     string
	Concurrency    int
	Timeout        time.Duration
	IdleTimeout    time.Duration
	TaskID         string
	RunID          string
	NoIntegrate    bool
	EventsFile     string
	SkipWorker     bool
	SkipFinal      bool
	NoFinalChecks  bool
	Feedback       string
	CommitMsg      string
	CleanID        string
	AutoClean      bool
	PruneStale     bool
	DryRun         bool
	ReportPath     string
	StatusPath     string
	Watch          bool
	Sandbox        bool
	Runner         string
	RunnerExplicit bool
	Events         string
	MaxTokens      int64
	Plain          bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := Execute(ctx, os.Args[1:]); err != nil {
		os.Exit(scheduler.ExitCodeForError(err))
	}
}

// Execute runs the root Cobra command with normalized CLI arguments.
func Execute(ctx context.Context, args []string) error {
	cmd := NewRootCmd(ctx)
	cmd.SetArgs(normalizeLegacyFlags(args))
	return cmd.Execute()
}

// NewRootCmd constructs the root Cobra command and registers all subcommands.
func NewRootCmd(ctx context.Context) *cobra.Command {
	return newRootCmdWithRunner(ctx, runCtx)
}

func newRootCmdWithRunner(ctx context.Context, runFn func(context.Context, Config) error) *cobra.Command {
	var cfg Config

	cmd := &cobra.Command{
		Use:          "takt",
		Short:        "Orchestrate multi-task coding plans in isolated git worktrees",
		Version:      resolveVersion(version, debug.ReadBuildInfo),
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg.RunnerExplicit = cmd.Flags().Changed("runner")
			if cfg.NoFinalChecks {
				cfg.SkipFinal = true
			}
			return runFn(ctx, cfg)
		},
	}
	bindRunFlags(cmd, &cfg)

	cmd.AddCommand(
		newRunCmd(ctx, runFn),
		newReadyCmd(),
		newIntegrateCmd(ctx),
		newEventsCmd(ctx),
		newPauseCmd(),
		newMCPCmd(ctx),
		newStatusCmd(),
		newWatchCmd(ctx),
		newCleanCmd(ctx),
		newCheckCmd(ctx),
		newInitCmd(),
		newRetryCmd(),
		newApproveScopeCmd(),
		newInspectCmd(),
		newResumeCmd(ctx),
		newLintCmd(),
		newPlanOptimizeCmd(),
		newDoctorCmd(ctx),
		newNewCmd(ctx),
	)
	return cmd
}

func bindRunFlags(cmd *cobra.Command, cfg *Config) {
	f := cmd.Flags()
	f.StringVar(&cfg.PlanPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	f.StringVar(&cfg.ReviewPath, "review", ".agents/REVIEW.md", "Path to review log markdown file")
	f.IntVar(&cfg.Concurrency, "concurrency", 3, "Max parallel workers per wave")
	f.DurationVar(&cfg.Timeout, "timeout", 6*time.Minute, "Timeout per worker invocation")
	f.DurationVar(&cfg.IdleTimeout, "idle-timeout", 2*time.Minute, "Kill worker if no stdout JSON events arrive within duration (0 disables)")
	f.StringVar(&cfg.TaskID, "task", "", "Optional single task ID to execute")
	f.StringVar(&cfg.RunID, "run-id", "", "Optional run ID for grouping concurrent single-task runs under .agents/runs/<run-id>")
	f.BoolVar(&cfg.NoIntegrate, "no-integrate", false, "Commit verified task changes on wt/<id> without merging onto the feature branch")
	f.StringVar(&cfg.EventsFile, "events-file", "", "Optional extra NDJSON events output file path")
	f.BoolVar(&cfg.SkipWorker, "skip-worker", false, "Skip invoking worker; verify and integrate existing worktree")
	f.BoolVar(&cfg.SkipFinal, "skip-final", false, "Skip repository-wide final_checks")
	f.BoolVar(&cfg.NoFinalChecks, "no-final-checks", false, "Skip repository-wide final_checks (deprecated alias of --skip-final)")
	_ = f.MarkHidden("no-final-checks")
	_ = f.MarkDeprecated("no-final-checks", "use --skip-final instead")
	f.StringVar(&cfg.Feedback, "feedback", "", "Optional file path with audit findings for --task fix runs")
	f.StringVar(&cfg.CommitMsg, "commit-msg", "", "Optional commit message override for --task fix runs")
	f.StringVar(&cfg.CleanID, "clean", "", "Clean worktree and wt/<id> branch for task ID and exit")
	f.BoolVar(&cfg.AutoClean, "auto-clean", false, "Automatically clean DONE task worktrees and wt/<id> branches after all tasks finish")
	f.BoolVar(&cfg.PruneStale, "prune-stale", false, "Clean DONE task worktrees and orphan .worktrees/* directories, then run git worktree prune")
	f.BoolVar(&cfg.DryRun, "dry-run", false, "Validate PLAN.json, DAG, writable_files, context_files, and context budgets without executing workers or modifying git state")
	f.StringVar(&cfg.ReportPath, "report", ".agents/last-run.json", "Path to write structured JSON run report (empty disables)")
	f.StringVar(&cfg.StatusPath, "status", ".agents/status.json", "Path to write live atomic JSON progress status (empty disables)")
	f.BoolVar(&cfg.Watch, "watch", false, "Watch live progress from status JSON file and exit when all tasks finish")
	f.BoolVar(&cfg.Sandbox, "sandbox", false, "Run workers inside OS sandbox (sandbox-exec on macOS, bwrap on Linux)")
	f.StringVar(&cfg.Runner, "runner", "", "Worker adapter name (pi, opencode, commandcode, kiro, kilo, cursor, copilot, claude, codex, or custom runner in orchestrator.json); empty auto-detects an installed built-in")
	f.StringVar(&cfg.Events, "events", ui.EventFormatText, "Stdout progress event format: text (human-readable) or json (NDJSON)")
	f.Int64Var(&cfg.MaxTokens, "max-tokens", 0, "Cumulative token budget; stop the run when exceeded (0 disables)")
	f.BoolVar(&cfg.Plain, "plain", false, "Disable TTY live progress rendering; emit plain lines")
}

// normalizeLegacyFlags converts Go flag-style multi-character single-dash flags
// (e.g., -plan, -dry-run) into Cobra/pflag double-dash flags (--plan, --dry-run).
func normalizeLegacyFlags(args []string) []string {
	out := make([]string, 0, len(args))
	stop := false
	for _, arg := range args {
		if stop {
			out = append(out, arg)
			continue
		}
		if arg == "--" {
			stop = true
			out = append(out, arg)
			continue
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
			name := strings.TrimPrefix(arg, "-")
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
			}
			if len(name) > 1 && ((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z')) {
				out = append(out, "-"+arg)
				continue
			}
		}
		out = append(out, arg)
	}
	return out
}

func runCtx(ctx context.Context, cfg Config) error {
	return runWithDeps(ctx, cfg, defaultRunDeps())
}

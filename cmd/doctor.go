package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

// DoctorStatus represents the severity/outcome of a single diagnostic check.
type DoctorStatus string

const (
	DoctorOK    DoctorStatus = "ok"
	DoctorWarn  DoctorStatus = "warn"
	DoctorError DoctorStatus = "error"
	DoctorInfo  DoctorStatus = "info"
)

// DoctorCheck describes one environment or configuration check performed by takt doctor.
type DoctorCheck struct {
	Category   string       `json:"category"`
	Name       string       `json:"name"`
	Status     DoctorStatus `json:"status"`
	Message    string       `json:"message"`
	Suggestion string       `json:"suggestion,omitempty"`
}

// RunnerDiagnostic describes availability and version probing for a single runner adapter.
type RunnerDiagnostic struct {
	Name      string       `json:"name"`
	Binary    string       `json:"binary,omitempty"`
	Path      string       `json:"path,omitempty"`
	Version   string       `json:"version,omitempty"`
	Available bool         `json:"available"`
	Status    DoctorStatus `json:"status"`
	Message   string       `json:"message"`
}

// DoctorSummary counts diagnostic outcomes by status.
type DoctorSummary struct {
	OK    int `json:"ok"`
	Warn  int `json:"warn"`
	Error int `json:"error"`
	Info  int `json:"info"`
}

// DoctorReport is the structured output of takt doctor.
type DoctorReport struct {
	RepoRoot string             `json:"repo_root"`
	Healthy  bool               `json:"healthy"`
	Summary  DoctorSummary      `json:"summary"`
	Checks   []DoctorCheck      `json:"checks"`
	Runners  []RunnerDiagnostic `json:"runners"`
}

// DoctorOptions configures a takt doctor run.
type DoctorOptions struct {
	RepoRoot     string
	PlanPath     string
	Runner       string
	Sandbox      bool
	AllRunners   bool
	ProbeVersion bool
	ProbeTimeout time.Duration

	prober runnerProber
}

// runnerProber abstracts binary lookup and --version probing for testability.
type runnerProber interface {
	LookPath(name string) (string, error)
	ProbeVersion(ctx context.Context, bin string, timeout time.Duration) (string, error)
}

type execRunnerProber struct{}

func (execRunnerProber) LookPath(name string) (string, error) {
	return exec.LookPath(name)
}

func (execRunnerProber) ProbeVersion(ctx context.Context, bin string, timeout time.Duration) (string, error) {
	pCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(pCtx, bin, "--version")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return out.String(), nil
}

func newDoctorCmd(ctx context.Context) *cobra.Command {
	var opts DoctorOptions
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Run preflight, git, sandbox, plan, and runner diagnostics",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDoctor(ctx, cmd.OutOrStdout(), opts, asJSON)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.PlanPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	f.StringVar(&opts.Runner, "runner", "", "Specific runner adapter to check (defaults to plan/pi)")
	f.BoolVar(&opts.Sandbox, "sandbox", false, "Require OS sandbox wrapper (sandbox-exec/bwrap)")
	f.BoolVar(&opts.AllRunners, "all-runners", false, "Check all registered built-in and custom runners")
	f.BoolVar(&opts.ProbeVersion, "probe-version", true, "Probe runner binaries with --version")
	f.BoolVar(&asJSON, "json", false, "Emit doctor report as JSON")
	return cmd
}

func runDoctor(ctx context.Context, out io.Writer, opts DoctorOptions, asJSON bool) error {
	repoRoot, err := os.Getwd()
	if err != nil {
		return err
	}
	opts.RepoRoot = repoRoot
	opts.ProbeTimeout = 5 * time.Second

	report := RunDoctor(ctx, opts)
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		printDoctorReport(out, report)
	}

	if !report.Healthy {
		return fmt.Errorf("doctor found %d error(s)", report.Summary.Error)
	}
	return nil
}

// RunDoctor executes environment, git, sandbox, config, plan, and runner diagnostics.
func RunDoctor(ctx context.Context, opts DoctorOptions) DoctorReport {
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = 5 * time.Second
	}
	report := DoctorReport{
		RepoRoot: opts.RepoRoot,
	}

	addCheck := func(c DoctorCheck) {
		report.Checks = append(report.Checks, c)
		switch c.Status {
		case DoctorOK:
			report.Summary.OK++
		case DoctorWarn:
			report.Summary.Warn++
		case DoctorError:
			report.Summary.Error++
		case DoctorInfo:
			report.Summary.Info++
		}
	}

	// 1. Git repository & worktree hygiene
	if topLevel, err := vcs.GitOutput(opts.RepoRoot, "rev-parse", "--show-toplevel"); err != nil {
		addCheck(DoctorCheck{
			Category:   "git",
			Name:       "repository",
			Status:     DoctorError,
			Message:    fmt.Sprintf("not a git repository: %v", err),
			Suggestion: "run takt inside a git repository (git init)",
		})
	} else {
		if resolved := strings.TrimSpace(topLevel); resolved != "" {
			report.RepoRoot = resolved
		}
		branch, bErr := vcs.GitOutput(report.RepoRoot, "rev-parse", "--abbrev-ref", "HEAD")
		branchName := strings.TrimSpace(branch)
		if bErr != nil || branchName == "" {
			branchName = "unknown"
		}
		addCheck(DoctorCheck{
			Category: "git",
			Name:     "repository",
			Status:   DoctorOK,
			Message:  fmt.Sprintf("git repo ok (branch=%s)", branchName),
		})

		if porcelain, err := vcs.GitOutput(report.RepoRoot, "status", "--porcelain", "-uall"); err != nil {
			addCheck(DoctorCheck{
				Category: "git",
				Name:     "working_tree",
				Status:   DoctorError,
				Message:  fmt.Sprintf("git status failed: %v", err),
			})
		} else {
			dirty := collectDirtyOutsideAgents(porcelain)
			if len(dirty) > 0 {
				addCheck(DoctorCheck{
					Category:   "git",
					Name:       "working_tree",
					Status:     DoctorWarn,
					Message:    fmt.Sprintf("dirty files outside .agents/: %s", strings.Join(dirty, ", ")),
					Suggestion: "commit or stash changes before running takt",
				})
			} else {
				addCheck(DoctorCheck{
					Category: "git",
					Name:     "working_tree",
					Status:   DoctorOK,
					Message:  "working tree clean outside .agents/",
				})
			}
		}

		if err := vcs.GitRun(report.RepoRoot, "check-ignore", "-q", ".worktrees/"); err != nil {
			addCheck(DoctorCheck{
				Category:   "git",
				Name:       "worktrees_gitignore",
				Status:     DoctorError,
				Message:    ".worktrees/ is not ignored by git",
				Suggestion: "add .worktrees/ to .gitignore",
			})
		} else {
			addCheck(DoctorCheck{
				Category: "git",
				Name:     "worktrees_gitignore",
				Status:   DoctorOK,
				Message:  ".worktrees/ is ignored by git",
			})
		}

		wtDir := filepath.Join(report.RepoRoot, ".worktrees")
		if entries, err := os.ReadDir(wtDir); err == nil {
			var dirs int
			for _, e := range entries {
				if e.IsDir() {
					dirs++
				}
			}
			if dirs > 0 {
				addCheck(DoctorCheck{
					Category:   "git",
					Name:       "stale_worktrees",
					Status:     DoctorWarn,
					Message:    fmt.Sprintf("found %d existing worktree directory(ies) under .worktrees/", dirs),
					Suggestion: "clean up with `git worktree prune` or remove unused directories",
				})
			}
		}
	}

	// 2. OS Sandbox check
	if err := worker.CheckSandboxAvailable(); err != nil {
		st := DoctorWarn
		if opts.Sandbox {
			st = DoctorError
		}
		addCheck(DoctorCheck{
			Category:   "sandbox",
			Name:       "os_sandbox",
			Status:     st,
			Message:    err.Error(),
			Suggestion: "install sandbox-exec (macOS) or bubblewrap/bwrap (Linux) to use -sandbox",
		})
	} else {
		addCheck(DoctorCheck{
			Category: "sandbox",
			Name:     "os_sandbox",
			Status:   DoctorOK,
			Message:  "OS sandbox wrapper available",
		})
	}

	// 3. Config & worker registry
	registry, regErr := buildWorkerRegistry(report.RepoRoot)
	if regErr != nil {
		addCheck(DoctorCheck{
			Category:   "config",
			Name:       "runner_registry",
			Status:     DoctorError,
			Message:    fmt.Sprintf("failed to load runner config: %v", regErr),
			Suggestion: "check .agents/orchestrator.json or user runner config syntax",
		})
		registry = worker.NewRegistry()
	} else {
		addCheck(DoctorCheck{
			Category: "config",
			Name:     "runner_registry",
			Status:   DoctorOK,
			Message:  fmt.Sprintf("loaded %d runner adapter(s)", len(registry.Names())),
		})
	}

	// 4. Optional Plan check
	var loadedPlan *plan.Plan
	planPath := strings.TrimSpace(opts.PlanPath)
	if planPath == "" {
		planPath = ".agents/PLAN.json"
	}
	absPlan := planPath
	if !filepath.IsAbs(absPlan) {
		absPlan = filepath.Join(report.RepoRoot, absPlan)
	}
	if _, statErr := os.Stat(absPlan); errors.Is(statErr, os.ErrNotExist) {
		addCheck(DoctorCheck{
			Category: "plan",
			Name:     "plan_file",
			Status:   DoctorInfo,
			Message:  fmt.Sprintf("plan file %s not found (skipped plan checks)", planPath),
		})
	} else if p, err := plan.LoadPlanForRepo(report.RepoRoot, absPlan); err != nil {
		addCheck(DoctorCheck{
			Category:   "plan",
			Name:       "plan_file",
			Status:     DoctorError,
			Message:    fmt.Sprintf("invalid plan %s: %v", planPath, err),
			Suggestion: "fix plan JSON schema or run `takt lint`",
		})
	} else {
		loadedPlan = p
		lintReport := plan.LintPlan(p)
		if !lintReport.Valid {
			addCheck(DoctorCheck{
				Category:   "plan",
				Name:       "plan_lint",
				Status:     DoctorError,
				Message:    fmt.Sprintf("plan %s has lint errors (%d task(s))", planPath, len(p.Tasks)),
				Suggestion: "run `takt lint` for details",
			})
		} else if len(lintReport.Issues) > 0 {
			addCheck(DoctorCheck{
				Category:   "plan",
				Name:       "plan_lint",
				Status:     DoctorWarn,
				Message:    fmt.Sprintf("plan %s valid with %d warning(s) (%d task(s))", planPath, len(lintReport.Issues), len(p.Tasks)),
				Suggestion: "run `takt lint` to inspect warnings",
			})
		} else {
			addCheck(DoctorCheck{
				Category: "plan",
				Name:     "plan_lint",
				Status:   DoctorOK,
				Message:  fmt.Sprintf("plan %s valid (%d task(s), branch=%s)", planPath, len(p.Tasks), p.FeatureBranch),
			})
		}
	}

	// 5. Runner diagnostics
	prober := opts.prober
	if prober == nil {
		prober = execRunnerProber{}
	}
	targetRunners := selectDoctorRunners(opts, loadedPlan, registry)
	var activeSet map[string]bool
	if opts.AllRunners {
		activeRunners := selectActiveDoctorRunners(opts, loadedPlan, registry)
		activeSet = make(map[string]bool, len(activeRunners))
		for _, n := range activeRunners {
			activeSet[strings.ToLower(strings.TrimSpace(n))] = true
		}
		seen := make(map[string]bool, len(targetRunners))
		for _, n := range targetRunners {
			seen[strings.ToLower(strings.TrimSpace(n))] = true
		}
		for _, n := range activeRunners {
			key := strings.ToLower(strings.TrimSpace(n))
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			targetRunners = append(targetRunners, key)
		}
	}

	diagnostics := diagnoseRunnersConcurrently(ctx, registry, targetRunners, opts.ProbeVersion, opts.ProbeTimeout, prober)
	availableRunners := 0
	for _, diag := range diagnostics {
		if diag.Available {
			availableRunners++
		}
		if opts.AllRunners && !diag.Available && diag.Status == DoctorError && !activeSet[strings.ToLower(strings.TrimSpace(diag.Name))] {
			diag.Status = DoctorInfo
			diag.Message = "optional runner not installed: " + diag.Message
		}
		report.Runners = append(report.Runners, diag)
		switch diag.Status {
		case DoctorOK:
			report.Summary.OK++
		case DoctorWarn:
			report.Summary.Warn++
		case DoctorError:
			report.Summary.Error++
		case DoctorInfo:
			report.Summary.Info++
		}
	}
	if opts.AllRunners && availableRunners == 0 {
		addCheck(DoctorCheck{
			Category:   "runners",
			Name:       "all_runners",
			Status:     DoctorError,
			Message:    "no runner binaries are available",
			Suggestion: "install at least one supported runner CLI (e.g. pi) or configure a custom runner",
		})
	}

	report.Healthy = report.Summary.Error == 0
	return report
}

func collectDirtyOutsideAgents(porcelain string) []string {
	var dirty []string
	for _, line := range strings.Split(porcelain, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := vcs.ParsePorcelainPath(line)
		if f == "" || f == ".agents" || strings.HasPrefix(f, ".agents/") {
			continue
		}
		dirty = append(dirty, f)
	}
	return dirty
}

func selectDoctorRunners(opts DoctorOptions, p *plan.Plan, registry *worker.Registry) []string {
	if opts.AllRunners {
		return registry.Names()
	}
	if strings.TrimSpace(opts.Runner) != "" {
		return []string{strings.ToLower(strings.TrimSpace(opts.Runner))}
	}
	if p != nil {
		return collectNeededRunners(Config{Runner: "pi"}, p)
	}
	return []string{"pi"}
}

// selectActiveDoctorRunners resolves the runner(s) required by the plan or CLI
// configuration, ignoring --all-runners.
func selectActiveDoctorRunners(opts DoctorOptions, p *plan.Plan, registry *worker.Registry) []string {
	opts.AllRunners = false
	return selectDoctorRunners(opts, p, registry)
}

type cachedLookPathCall struct {
	done chan struct{}
	path string
	err  error
}

type cachedVersionCall struct {
	done chan struct{}
	out  string
	err  error
}

// probeDeduper caches binary lookup and version probes keyed by binary name and
// resolved path so shared binaries are probed only once.
type probeDeduper struct {
	prober   runnerProber
	mu       sync.Mutex
	lookups  map[string]*cachedLookPathCall
	versions map[string]*cachedVersionCall
}

func newProbeDeduper(prober runnerProber) *probeDeduper {
	return &probeDeduper{
		prober:   prober,
		lookups:  make(map[string]*cachedLookPathCall),
		versions: make(map[string]*cachedVersionCall),
	}
}

func (d *probeDeduper) LookPath(name string) (string, error) {
	d.mu.Lock()
	if call, ok := d.lookups[name]; ok {
		d.mu.Unlock()
		<-call.done
		return call.path, call.err
	}
	call := &cachedLookPathCall{done: make(chan struct{})}
	d.lookups[name] = call
	d.mu.Unlock()

	call.path, call.err = d.prober.LookPath(name)
	close(call.done)
	return call.path, call.err
}

func (d *probeDeduper) ProbeVersion(ctx context.Context, bin string, timeout time.Duration) (string, error) {
	d.mu.Lock()
	if call, ok := d.versions[bin]; ok {
		d.mu.Unlock()
		<-call.done
		return call.out, call.err
	}
	call := &cachedVersionCall{done: make(chan struct{})}
	d.versions[bin] = call
	d.mu.Unlock()

	call.out, call.err = d.prober.ProbeVersion(ctx, bin, timeout)
	close(call.done)
	return call.out, call.err
}

// diagnoseRunnersConcurrently probes all runners in parallel and returns
// diagnostics in the same order as names.
func diagnoseRunnersConcurrently(ctx context.Context, registry *worker.Registry, names []string, probeVersion bool, timeout time.Duration, prober runnerProber) []RunnerDiagnostic {
	if prober == nil {
		prober = execRunnerProber{}
	}
	diags := make([]RunnerDiagnostic, len(names))
	if len(names) == 0 {
		return diags
	}
	deduper := newProbeDeduper(prober)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(idx int, runnerName string) {
			defer wg.Done()
			diags[idx] = diagnoseRunnerWithProber(ctx, registry, runnerName, probeVersion, timeout, deduper)
		}(i, name)
	}
	wg.Wait()
	return diags
}

func diagnoseRunner(ctx context.Context, registry *worker.Registry, name string, probeVersion bool, timeout time.Duration) RunnerDiagnostic {
	return diagnoseRunnerWithProber(ctx, registry, name, probeVersion, timeout, execRunnerProber{})
}

func diagnoseRunnerWithProber(ctx context.Context, registry *worker.Registry, name string, probeVersion bool, timeout time.Duration, prober runnerProber) RunnerDiagnostic {
	if prober == nil {
		prober = execRunnerProber{}
	}
	diag := RunnerDiagnostic{
		Name: name,
	}
	adapter, err := registry.Get(name)
	if err != nil {
		diag.Status = DoctorError
		diag.Message = err.Error()
		return diag
	}
	bp, ok := adapter.(worker.BinaryProvider)
	if !ok {
		diag.Available = true
		diag.Status = DoctorOK
		diag.Message = "in-process adapter (no external binary)"
		return diag
	}
	bin := strings.TrimSpace(bp.BinaryName())
	diag.Binary = bin
	if bin == "" {
		diag.Status = DoctorError
		diag.Message = "empty binary name"
		return diag
	}
	resolved, err := prober.LookPath(bin)
	if err != nil {
		diag.Status = DoctorError
		diag.Message = fmt.Sprintf("binary %q not found in PATH", bin)
		return diag
	}
	diag.Path = resolved
	diag.Available = true

	if probeVersion {
		out, runErr := prober.ProbeVersion(ctx, resolved, timeout)
		if runErr != nil {
			diag.Status = DoctorWarn
			diag.Message = fmt.Sprintf("found at %s, but `--version` probe failed: %v", resolved, runErr)
			return diag
		}
		ver := firstLineSummary(out, 120)
		diag.Version = ver
		diag.Status = DoctorOK
		if ver != "" {
			diag.Message = fmt.Sprintf("ready (%s, %s)", resolved, ver)
		} else {
			diag.Message = fmt.Sprintf("ready (%s)", resolved)
		}
		return diag
	}

	diag.Status = DoctorOK
	diag.Message = fmt.Sprintf("found at %s", resolved)
	return diag
}

func firstLineSummary(s string, maxLen int) string {
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			if len(trimmed) > maxLen {
				return trimmed[:maxLen] + "..."
			}
			return trimmed
		}
	}
	return ""
}

func printDoctorReport(out io.Writer, r DoctorReport) {
	fmt.Fprintf(out, "Takt Doctor (%s): healthy=%t ok=%d warn=%d error=%d info=%d\n",
		r.RepoRoot, r.Healthy, r.Summary.OK, r.Summary.Warn, r.Summary.Error, r.Summary.Info)
	for _, c := range r.Checks {
		fmt.Fprintf(out, "  [%s] %s/%s: %s\n", strings.ToUpper(string(c.Status)), c.Category, c.Name, c.Message)
		if c.Suggestion != "" {
			fmt.Fprintf(out, "         suggestion: %s\n", c.Suggestion)
		}
	}
	if len(r.Runners) > 0 {
		fmt.Fprintln(out, "Runners:")
		for _, rd := range r.Runners {
			fmt.Fprintf(out, "  [%s] %s: %s\n", strings.ToUpper(string(rd.Status)), rd.Name, rd.Message)
		}
	}
}

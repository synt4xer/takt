package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
)

type newOptions struct {
	planPath string
	branch   string
	force    bool
}

type newDeps struct {
	getwd        func() (string, error)
	headCommit   func(repoRoot string) (string, error)
	detectChecks func(repoRoot string) (lang string, waveChecks, finalChecks []string)
	savePlan     func(planPath string, p *plan.Plan) error
	fileExists   func(path string) bool
}

func defaultNewDeps() newDeps {
	return newDeps{
		getwd: os.Getwd,
		headCommit: func(repoRoot string) (string, error) {
			out, err := vcs.GitOutput(repoRoot, "rev-parse", "HEAD")
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(out), nil
		},
		detectChecks: detectProjectChecks,
		savePlan:     plan.SavePlan,
		fileExists: func(path string) bool {
			_, err := os.Stat(path)
			return err == nil
		},
	}
}

func newNewCmd(ctx context.Context) *cobra.Command {
	_ = ctx
	var opts newOptions
	cmd := &cobra.Command{
		Use:   "new <goal>",
		Short: "Scaffold a new starter plan from a goal",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runNew(cmd.OutOrStdout(), opts, strings.Join(args, " "))
		},
	}
	cmd.Flags().StringVar(&opts.planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	cmd.Flags().StringVar(&opts.branch, "branch", "", "Override feature_branch (default: feat/<goal-slug>)")
	cmd.Flags().BoolVar(&opts.force, "force", false, "Overwrite existing plan file")
	return cmd
}

func runNew(out io.Writer, opts newOptions, rawGoal string) error {
	return runNewWithDeps(out, opts, rawGoal, defaultNewDeps())
}

func runNewWithDeps(out io.Writer, opts newOptions, rawGoal string, deps newDeps) error {
	if deps.getwd == nil {
		deps.getwd = os.Getwd
	}
	if deps.headCommit == nil {
		deps.headCommit = defaultNewDeps().headCommit
	}
	if deps.detectChecks == nil {
		deps.detectChecks = detectProjectChecks
	}
	if deps.savePlan == nil {
		deps.savePlan = plan.SavePlan
	}
	if deps.fileExists == nil {
		deps.fileExists = func(path string) bool {
			_, err := os.Stat(path)
			return err == nil
		}
	}

	goal := strings.TrimSpace(rawGoal)
	if goal == "" {
		return errors.New("goal must not be empty")
	}
	planRel := strings.TrimSpace(opts.planPath)
	if planRel == "" {
		planRel = ".agents/PLAN.json"
	}

	repoRoot, err := deps.getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	planPath := planRel
	if !filepath.IsAbs(planPath) {
		planPath = filepath.Join(repoRoot, planRel)
	}

	branch := strings.TrimSpace(opts.branch)
	if branch == "" {
		branch = "feat/" + slugifyGoal(goal)
	}
	if err := plan.ValidateBranchName(branch); err != nil {
		return fmt.Errorf("invalid branch %q: %w", branch, err)
	}

	if deps.fileExists(planPath) && !opts.force {
		return fmt.Errorf("plan already exists at %q (use --force to overwrite)", planPath)
	}

	baseCommit := ""
	if head, herr := deps.headCommit(repoRoot); herr == nil {
		baseCommit = strings.TrimSpace(head)
	}

	_, waveChecks, finalChecks := deps.detectChecks(repoRoot)
	if waveChecks == nil {
		waveChecks = []string{}
	}
	if finalChecks == nil {
		finalChecks = []string{}
	}

	targetedChecks := append([]string(nil), waveChecks...)
	nonTestable := len(targetedChecks) == 0
	if targetedChecks == nil {
		targetedChecks = []string{}
	}

	title := goal
	commitMsg := "feat: " + strings.ToLower(strings.TrimSuffix(goal, "."))

	p := &plan.Plan{
		FeatureBranch: branch,
		BaseCommit:    baseCommit,
		Model:         plan.DefaultModel,
		WaveChecks:    waveChecks,
		FinalChecks:   finalChecks,
		Tasks: []plan.Task{
			{
				ID:                 "T1",
				Wave:               1,
				Title:              title,
				Status:             plan.StatusTodo,
				Thinking:           "low",
				CommitMessage:      commitMsg,
				WritableFiles:      []string{},
				ContextFiles:       []string{},
				Requirements:       []string{"Implement: " + goal, "Replace this starter task's writable_files with the files this task may edit"},
				AcceptanceCriteria: []string{"Starter task customized with concrete writable_files and checks", "Targeted checks pass"},
				TargetedChecks:     targetedChecks,
				NonTestable:        nonTestable,
			},
		},
	}

	plan.ApplyPlanDefaults(p)

	_, optimized, err := plan.OptimizePlan(p)
	if err != nil {
		return fmt.Errorf("validate starter plan: %w", err)
	}

	report := plan.LintPlan(optimized)
	if !report.Valid {
		for _, iss := range report.Issues {
			if iss.Severity == "error" {
				return fmt.Errorf("starter plan lint failed [%s]: %s", iss.Code, iss.Message)
			}
		}
		return errors.New("starter plan lint failed")
	}

	if err := deps.savePlan(planPath, optimized); err != nil {
		return err
	}

	lintStatus := "valid"
	if len(report.Issues) > 0 {
		lintStatus = fmt.Sprintf("valid (%d warning(s))", len(report.Issues))
	}
	fmt.Fprintf(out, "[NEW] created %s branch=%s tasks=%d lint=%s\n", planPath, optimized.FeatureBranch, len(optimized.Tasks), lintStatus)
	return nil
}

// slugifyGoal converts a free-form goal into a git-branch-safe slug:
// lowercase, non-alphanumerics become "-", collapsed and trimmed, truncated
// at a word boundary. Empty results fall back to "new-plan".
func slugifyGoal(goal string) string {
	const maxLen = 48
	lower := strings.ToLower(strings.TrimSpace(goal))
	var b strings.Builder
	prevDash := true // trims leading separators
	for _, r := range lower {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > maxLen {
		cut := slug[:maxLen]
		if idx := strings.LastIndex(cut, "-"); idx > 0 {
			cut = cut[:idx]
		}
		slug = strings.Trim(cut, "-")
	}
	if slug == "" {
		return "new-plan"
	}
	return slug
}

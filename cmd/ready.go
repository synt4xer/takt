package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/scheduler"
)

func newReadyCmd() *cobra.Command {
	var planPath string
	var concurrency int
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "ready",
		Short: "List disjoint tasks ready to dispatch concurrently",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runReady(cmd.OutOrStdout(), planPath, concurrency, asJSON)
		},
	}
	cmd.Flags().StringVar(&planPath, "plan", ".agents/PLAN.json", "Path to plan JSON file")
	cmd.Flags().IntVar(&concurrency, "concurrency", 0, "Maximum number of ready tasks to return (0 = unlimited)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit ready report as JSON")
	return cmd
}

func runReady(out io.Writer, planPath string, concurrency int, asJSON bool) error {
	repoRoot, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	p, err := plan.LoadPlanForRepo(repoRoot, planPath)
	if err != nil {
		return err
	}
	report := scheduler.ComputeReadyTasks(repoRoot, p, concurrency)
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	fmt.Fprintf(out, "Ready: %d | Running: %d | Blocked: %d | Done: %d\n",
		len(report.Ready), len(report.Running), len(report.Blocked), len(report.Done))
	for _, t := range report.Ready {
		fmt.Fprintf(out, "  %s (wave %d, %s): %s [%s]\n",
			t.ID, t.Wave, t.Status, t.Title, strings.Join(t.WritableFiles, ", "))
	}
	return nil
}

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
)

func newEventsCmd(ctx context.Context) *cobra.Command {
	var runID string
	var afterSeq uint64
	var taskID string
	var limit int
	var follow bool
	var eventsFile string

	cmd := &cobra.Command{
		Use:   "events",
		Short: "Read or follow NDJSON events for a run",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			repoRoot, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("getwd: %w", err)
			}
			path := eventsFile
			if path == "" {
				if runID == "" {
					return fmt.Errorf("specify --run-id or --events-file")
				}
				if err := telemetry.ValidateRunID(runID); err != nil {
					return err
				}
				path = telemetry.RunEventsPath(repoRoot, runID)
			}
			out := cmd.OutOrStdout()
			emit := func(ev ui.ProgressEvent) error {
				data, err := json.Marshal(ev)
				if err != nil {
					return err
				}
				_, err = out.Write(append(data, '\n'))
				return err
			}
			if follow {
				_, err := ui.FollowEvents(ctx, path, afterSeq, taskID, 200*time.Millisecond, emit)
				return err
			}
			events, _, err := ui.ReadEvents(path, afterSeq, taskID, limit)
			if err != nil {
				return err
			}
			for _, ev := range events {
				if err := emit(ev); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&runID, "run-id", "", "Run ID under .agents/runs/<run-id>/events.jsonl")
	cmd.Flags().Uint64Var(&afterSeq, "after", 0, "Return only events with seq greater than this cursor")
	cmd.Flags().StringVar(&taskID, "task", "", "Filter events by task ID")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum number of events to return (0 = unlimited)")
	cmd.Flags().BoolVar(&follow, "follow", false, "Stream new events until interrupted")
	cmd.Flags().StringVar(&eventsFile, "events-file", "", "Explicit NDJSON events file path")
	return cmd
}

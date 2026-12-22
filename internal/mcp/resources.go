package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/vcs"
)

func listResources() []ResourceDef {
	return []ResourceDef{
		{URI: "takt://status", Name: "Live Status", Description: "Current .agents/status.json snapshot", MimeType: "application/json"},
		{URI: "takt://plan", Name: "Plan", Description: "Current .agents/PLAN.json", MimeType: "application/json"},
		{URI: "takt://events", Name: "Events", Description: "NDJSON event stream for latest run", MimeType: "application/x-ndjson"},
	}
}

func (s *Server) readResource(uri string) ([]ResourceContent, error) {
	switch {
	case uri == "takt://status":
		data, err := os.ReadFile(filepath.Join(s.repoRoot, ".agents", "status.json"))
		if err != nil {
			return nil, err
		}
		return []ResourceContent{{URI: uri, MimeType: "application/json", Text: string(data)}}, nil

	case uri == "takt://plan":
		data, err := os.ReadFile(filepath.Join(s.repoRoot, ".agents", "PLAN.json"))
		if err != nil {
			return nil, err
		}
		return []ResourceContent{{URI: uri, MimeType: "application/json", Text: string(data)}}, nil

	case uri == "takt://events":
		runID := s.sessions.LatestRunID()
		if runID == "" {
			return []ResourceContent{{URI: uri, MimeType: "application/x-ndjson", Text: ""}}, nil
		}
		events, _, err := ui.ReadEvents(telemetry.RunEventsPath(s.repoRoot, runID), 0, "", 200)
		if err != nil {
			return nil, err
		}
		var b strings.Builder
		for _, ev := range events {
			if raw, err := marshalCompact(ev); err == nil {
				b.Write(raw)
				b.WriteByte('\n')
			}
		}
		return []ResourceContent{{URI: uri, MimeType: "application/x-ndjson", Text: b.String()}}, nil

	case strings.HasPrefix(uri, "takt://tasks/") && strings.HasSuffix(uri, "/log"):
		taskID := strings.TrimSuffix(strings.TrimPrefix(uri, "takt://tasks/"), "/log")
		if err := vcs.ValidateTaskID(taskID); err != nil {
			return nil, err
		}
		logPath := filepath.Join(s.repoRoot, ".agents", "logs", taskID+".log")
		lines := ui.ReadLastLogLines(logPath, 200)
		return []ResourceContent{{URI: uri, MimeType: "text/plain", Text: strings.Join(lines, "\n")}}, nil

	case strings.HasPrefix(uri, "takt://tasks/") && strings.HasSuffix(uri, "/diff"):
		taskID := strings.TrimSuffix(strings.TrimPrefix(uri, "takt://tasks/"), "/diff")
		if err := vcs.ValidateTaskID(taskID); err != nil {
			return nil, err
		}
		wtDir := filepath.Join(s.repoRoot, ".worktrees", taskID)
		diff, err := vcs.GitOutput(wtDir, "diff")
		if err != nil {
			return nil, fmt.Errorf("worktree diff %s: %w", taskID, err)
		}
		return []ResourceContent{{URI: uri, MimeType: "text/x-diff", Text: diff}}, nil

	default:
		return nil, fmt.Errorf("unknown resource URI %q", uri)
	}
}

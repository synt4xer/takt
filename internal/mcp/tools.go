package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/synt4xer/takt/internal/scheduler"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/vcs"
)

func listTools() []ToolDef {
	return []ToolDef{
		{
			Name:        "takt_check",
			Description: "Validate PLAN.json, DAG, writable_files, and runner readiness.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"plan": map[string]any{"type": "string", "description": "Path to PLAN.json"},
				},
			},
		},
		{
			Name:        "takt_start",
			Description: "Start a takt run in the background (full-DAG or single-task with task_id).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"plan":         map[string]any{"type": "string"},
					"task_id":      map[string]any{"type": "string"},
					"run_id":       map[string]any{"type": "string"},
					"runner":       map[string]any{"type": "string"},
					"concurrency":  map[string]any{"type": "integer"},
					"no_integrate": map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "takt_run",
			Description: "Run takt synchronously and return exit code plus recent events.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"plan":         map[string]any{"type": "string"},
					"task_id":      map[string]any{"type": "string"},
					"run_id":       map[string]any{"type": "string"},
					"runner":       map[string]any{"type": "string"},
					"concurrency":  map[string]any{"type": "integer"},
					"no_integrate": map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "takt_status",
			Description: "Read live status snapshot or aggregated status for run_id.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "takt_events",
			Description: "Read NDJSON events after a sequence cursor for run_id.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id":  map[string]any{"type": "string"},
					"after":   map[string]any{"type": "integer"},
					"task_id": map[string]any{"type": "string"},
					"limit":   map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "takt_wait",
			Description: "Wait for a background run_id to finish or timeout, returning status and new events.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"run_id":      map[string]any{"type": "string"},
					"after":       map[string]any{"type": "integer"},
					"timeout_sec": map[string]any{"type": "integer"},
				},
				"required": []string{"run_id"},
			},
		},
		{
			Name:        "takt_inspect",
			Description: "Inspect task details, log tail, and optional diff.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string"},
					"plan":    map[string]any{"type": "string"},
					"lines":   map[string]any{"type": "integer"},
					"diff":    map[string]any{"type": "boolean"},
				},
				"required": []string{"task_id"},
			},
		},
		{
			Name:        "takt_control",
			Description: "Send control actions: pause, resume, retry, approve-scope, or integrate.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":  map[string]any{"type": "string", "enum": []string{"pause", "resume", "retry", "approve-scope", "integrate"}},
					"task_id": map[string]any{"type": "string"},
					"file":    map[string]any{"type": "string"},
					"plan":    map[string]any{"type": "string"},
				},
				"required": []string{"action"},
			},
		},
	}
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) ToolResult {
	var args map[string]any
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return ErrorToolResult(fmt.Errorf("invalid tool arguments: %w", err))
		}
	}
	if args == nil {
		args = map[string]any{}
	}

	switch name {
	case "takt_check":
		cmdArgs := []string{"check"}
		if p := strArg(args, "plan"); p != "" {
			if err := s.validatePlanPath(p); err != nil {
				return ErrorToolResult(err)
			}
			cmdArgs = append(cmdArgs, "--plan", p)
		}
		out, err := s.runSubcommand(ctx, cmdArgs...)
		if err != nil {
			return ErrorToolResult(fmt.Errorf("%w: %s", err, strings.TrimSpace(out)))
		}
		return JSONToolResult(map[string]any{"ok": true, "output": out})

	case "takt_start":
		runID, taskID, cmdArgs, err := s.buildRunArgs(args)
		if err != nil {
			return ErrorToolResult(err)
		}
		sess, err := s.sessions.Start(ctx, runID, taskID, cmdArgs)
		if err != nil {
			return ErrorToolResult(err)
		}
		return JSONToolResult(map[string]any{
			"run_id":  sess.RunID,
			"task_id": sess.TaskID,
			"pid":     sess.PID,
			"status":  "started",
		})

	case "takt_run":
		runID, taskID, cmdArgs, err := s.buildRunArgs(args)
		if err != nil {
			return ErrorToolResult(err)
		}
		sess, err := s.sessions.Start(ctx, runID, taskID, cmdArgs)
		if err != nil {
			return ErrorToolResult(err)
		}
		<-sess.Done()
		_, code, stderr, _ := sess.ExitInfo()
		events, cursor, _ := ui.ReadEvents(telemetry.RunEventsPath(s.repoRoot, runID), 0, taskID, 100)
		return JSONToolResult(map[string]any{
			"run_id":    runID,
			"exit_code": code,
			"cursor":    cursor,
			"events":    events,
			"stderr":    stderr,
		})

	case "takt_status":
		runID := strArg(args, "run_id")
		if runID != "" {
			if err := telemetry.ValidateRunID(runID); err != nil {
				return ErrorToolResult(err)
			}
			live, err := ui.AggregateRunStatus(telemetry.RunDir(s.repoRoot, runID), "")
			if err != nil {
				return ErrorToolResult(err)
			}
			for _, t := range live.Tasks {
				if t.Status == "IN_PROGRESS" && vcs.IsPIDAlive(t.PID) {
					live.ProcessAlive = true
					break
				}
			}
			return JSONToolResult(live)
		}
		data, err := s.readStatusFile()
		if err != nil {
			return ErrorToolResult(err)
		}
		return JSONToolResult(data)

	case "takt_events":
		runID := strArg(args, "run_id")
		if runID == "" {
			runID = s.sessions.LatestRunID()
		}
		if runID == "" {
			return JSONToolResult(map[string]any{"events": []ui.ProgressEvent{}, "cursor": 0})
		}
		if err := telemetry.ValidateRunID(runID); err != nil {
			return ErrorToolResult(err)
		}
		afterInt := intArg(args, "after", 0)
		if afterInt < 0 {
			return ErrorToolResult(fmt.Errorf("after must be >= 0, got %d", afterInt))
		}
		after := uint64(afterInt)
		limit := intArg(args, "limit", 100)
		taskID := strArg(args, "task_id")
		if taskID != "" {
			if err := vcs.ValidateTaskID(taskID); err != nil {
				return ErrorToolResult(err)
			}
		}
		events, cursor, err := ui.ReadEvents(telemetry.RunEventsPath(s.repoRoot, runID), after, taskID, limit)
		if err != nil {
			return ErrorToolResult(err)
		}
		return JSONToolResult(map[string]any{"run_id": runID, "events": events, "cursor": cursor})

	case "takt_wait":
		runID := strArg(args, "run_id")
		if err := telemetry.ValidateRunID(runID); err != nil {
			return ErrorToolResult(err)
		}
		afterInt := intArg(args, "after", 0)
		if afterInt < 0 {
			return ErrorToolResult(fmt.Errorf("after must be >= 0, got %d", afterInt))
		}
		after := uint64(afterInt)
		timeoutSec := intArg(args, "timeout_sec", 60)
		if timeoutSec <= 0 {
			timeoutSec = 60
		}
		sessions := s.sessions.All(runID)
		timedOut := false
		if len(sessions) > 0 {
			timer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
			defer timer.Stop()
			for _, sess := range sessions {
				select {
				case <-sess.Done():
				case <-timer.C:
					timedOut = true
				case <-ctx.Done():
					timedOut = true
				}
				if timedOut {
					break
				}
			}
		}
		events, cursor, _ := ui.ReadEvents(telemetry.RunEventsPath(s.repoRoot, runID), after, "", 200)
		live, _ := ui.AggregateRunStatus(telemetry.RunDir(s.repoRoot, runID), "")
		exitCode := 0
		finished := true
		if len(sessions) == 0 {
			if live.State == "running" || live.ActiveWorkers > 0 {
				finished = false
			}
		} else {
			for _, sess := range sessions {
				done, code, _, _ := sess.ExitInfo()
				if !done {
					finished = false
				}
				if exitCode == 0 && code != 0 {
					exitCode = code
				}
			}
		}
		return JSONToolResult(map[string]any{
			"run_id":    runID,
			"finished":  finished,
			"timed_out": timedOut,
			"exit_code": exitCode,
			"cursor":    cursor,
			"status":    live,
			"events":    events,
		})

	case "takt_inspect":
		taskID := strArg(args, "task_id")
		if err := vcs.ValidateTaskID(taskID); err != nil {
			return ErrorToolResult(err)
		}
		cmdArgs := []string{"inspect", taskID}
		if p := strArg(args, "plan"); p != "" {
			if err := s.validatePlanPath(p); err != nil {
				return ErrorToolResult(err)
			}
			cmdArgs = append(cmdArgs, "--plan", p)
		}
		if n := intArg(args, "lines", 0); n > 0 {
			cmdArgs = append(cmdArgs, "--lines", strconv.Itoa(n))
		}
		if boolArg(args, "diff") {
			cmdArgs = append(cmdArgs, "--diff")
		}
		out, err := s.runSubcommand(ctx, cmdArgs...)
		if err != nil {
			return ErrorToolResult(fmt.Errorf("%w: %s", err, strings.TrimSpace(out)))
		}
		return ToolResult{Content: []ToolContent{{Type: "text", Text: out}}}

	case "takt_control":
		return s.handleControlTool(ctx, args)

	default:
		return ErrorToolResult(fmt.Errorf("unknown tool %q", name))
	}
}

func (s *Server) handleControlTool(ctx context.Context, args map[string]any) ToolResult {
	action := strings.ToLower(strings.TrimSpace(strArg(args, "action")))
	taskID := strArg(args, "task_id")
	planPath := strArg(args, "plan")
	if planPath != "" {
		if err := s.validatePlanPath(planPath); err != nil {
			return ErrorToolResult(err)
		}
	}

	switch action {
	case "pause":
		if err := scheduler.AppendControlCommand(s.repoRoot, scheduler.ControlCommand{Action: scheduler.ControlActionPause}); err != nil {
			return ErrorToolResult(err)
		}
		return JSONToolResult(map[string]any{"action": "pause", "queued": true})

	case "resume":
		if err := scheduler.AppendControlCommand(s.repoRoot, scheduler.ControlCommand{Action: scheduler.ControlActionResume}); err != nil {
			return ErrorToolResult(err)
		}
		return JSONToolResult(map[string]any{"action": "resume", "queued": true})

	case "retry":
		if err := vcs.ValidateTaskID(taskID); err != nil {
			return ErrorToolResult(err)
		}
		cmdArgs := []string{"retry", taskID}
		if planPath != "" {
			cmdArgs = append(cmdArgs, "--plan", planPath)
		}
		out, err := s.runSubcommand(ctx, cmdArgs...)
		if err != nil {
			return ErrorToolResult(fmt.Errorf("%w: %s", err, strings.TrimSpace(out)))
		}
		return JSONToolResult(map[string]any{"action": "retry", "task_id": taskID, "output": strings.TrimSpace(out)})

	case "approve-scope":
		if err := vcs.ValidateTaskID(taskID); err != nil {
			return ErrorToolResult(err)
		}
		rel := vcs.NormalizeRelPath(strArg(args, "file"))
		if rel == "" || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
			return ErrorToolResult(fmt.Errorf("invalid file path %q", strArg(args, "file")))
		}
		cmdArgs := []string{"approve-scope", taskID, rel}
		if planPath != "" {
			cmdArgs = append(cmdArgs, "--plan", planPath)
		}
		out, err := s.runSubcommand(ctx, cmdArgs...)
		if err != nil {
			return ErrorToolResult(fmt.Errorf("%w: %s", err, strings.TrimSpace(out)))
		}
		return JSONToolResult(map[string]any{"action": "approve-scope", "task_id": taskID, "file": rel, "output": strings.TrimSpace(out)})

	case "integrate":
		if err := vcs.ValidateTaskID(taskID); err != nil {
			return ErrorToolResult(err)
		}
		cmdArgs := []string{"integrate", taskID}
		if planPath != "" {
			cmdArgs = append(cmdArgs, "--plan", planPath)
		}
		out, err := s.runSubcommand(ctx, cmdArgs...)
		if err != nil {
			return ErrorToolResult(fmt.Errorf("%w: %s", err, strings.TrimSpace(out)))
		}
		return JSONToolResult(map[string]any{"action": "integrate", "task_id": taskID, "output": strings.TrimSpace(out)})

	default:
		return ErrorToolResult(fmt.Errorf("unsupported control action %q", action))
	}
}

func (s *Server) buildRunArgs(args map[string]any) (runID string, taskID string, cmdArgs []string, err error) {
	runID = strArg(args, "run_id")
	if runID == "" {
		runID = telemetry.NewRunID(time.Now().UTC())
	} else if err = telemetry.ValidateRunID(runID); err != nil {
		return "", "", nil, err
	}
	cmdArgs = []string{"run", "--events", "json", "--run-id", runID}
	if p := strArg(args, "plan"); p != "" {
		if err = s.validatePlanPath(p); err != nil {
			return "", "", nil, err
		}
		cmdArgs = append(cmdArgs, "--plan", p)
	}
	if taskID = strArg(args, "task_id"); taskID != "" {
		if err = vcs.ValidateTaskID(taskID); err != nil {
			return "", "", nil, err
		}
		cmdArgs = append(cmdArgs, "--task", taskID)
	}
	if r := strArg(args, "runner"); r != "" {
		cmdArgs = append(cmdArgs, "--runner", r)
	}
	if c := intArg(args, "concurrency", 0); c > 0 {
		cmdArgs = append(cmdArgs, "--concurrency", strconv.Itoa(c))
	}
	if boolArg(args, "no_integrate") {
		cmdArgs = append(cmdArgs, "--no-integrate")
	}
	return runID, taskID, cmdArgs, nil
}

func (s *Server) validatePlanPath(p string) error {
	if p == "" {
		return nil
	}
	absRoot, err := filepath.Abs(s.repoRoot)
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}
	target := p
	if !filepath.IsAbs(target) {
		target = filepath.Join(absRoot, target)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("resolve plan path %q: %w", p, err)
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("plan path %q escapes repository root", p)
	}
	return nil
}

func (s *Server) runSubcommand(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, s.sessions.exePath, args...)
	cmd.Dir = s.repoRoot
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func strArg(args map[string]any, key string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func intArg(args map[string]any, key string, def int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		return def
	}
}

func boolArg(args map[string]any, key string) bool {
	v, ok := args[key]
	if !ok || v == nil {
		return false
	}
	b, _ := v.(bool)
	return b
}

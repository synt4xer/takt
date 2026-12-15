package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const MaxTaskLogBytes = 5 * 1024 * 1024

// ErrScopeExpansion indicates a worker requested an additional file via NEED_FILE:.
var ErrScopeExpansion = errors.New("scope expansion requested")

var needFileRegex = regexp.MustCompile(`(?m)^.*?\b(NEED_FILE:\s*[^\r\n]+)$`)

type piUsageCostJSON struct {
	Total float64 `json:"total"`
}

type piUsageJSON struct {
	Input      int64           `json:"input"`
	Output     int64           `json:"output"`
	CacheRead  int64           `json:"cacheRead"`
	CacheWrite int64           `json:"cacheWrite"`
	Cost       piUsageCostJSON `json:"cost"`
}

type piJSONEvent struct {
	Type       string          `json:"type"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
	IsError    bool            `json:"isError"`
	DurationMs float64         `json:"durationMs"`
	Message    struct {
		Role         string          `json:"role"`
		StopReason   string          `json:"stopReason"`
		ErrorMessage string          `json:"errorMessage"`
		Content      json.RawMessage `json:"content"`
		Usage        *piUsageJSON    `json:"usage"`
	} `json:"message"`
}

// ToolLoopDetector aborts stuck workers after repeated failing tool calls.
type ToolLoopDetector struct {
	consecutiveErrors    int
	lastToolName         string
	lastToolTarget       string
	lastFailedKey        string
	consecutiveSameFails int
}

// Observe inspects a single JSONL event line and returns an error when a failure loop is detected.
func (d *ToolLoopDetector) Observe(line []byte) error {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var ev piJSONEvent
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		return nil
	}
	switch ev.Type {
	case "tool_execution_start":
		d.lastToolName = ev.ToolName
		d.lastToolTarget = SummarizeToolArgs(ev.Args)
	case "tool_execution_end":
		if ev.IsError {
			d.consecutiveErrors++
			key := d.lastToolName + ":" + d.lastToolTarget
			if d.lastToolTarget != "" && key == d.lastFailedKey {
				d.consecutiveSameFails++
			} else {
				d.lastFailedKey = key
				d.consecutiveSameFails = 1
			}
			if d.consecutiveErrors >= 4 || d.consecutiveSameFails >= 3 {
				return fmt.Errorf("loop detected: %d consecutive failing tool calls (%s)", d.consecutiveErrors, key)
			}
		} else {
			d.consecutiveErrors = 0
			d.lastFailedKey = ""
			d.consecutiveSameFails = 0
		}
	}
	return nil
}

// ExtractNeedFileRequest extracts a `NEED_FILE: ...` directive from JSONL or plain text output.
func ExtractNeedFileRequest(line []byte) string {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '{' {
		var ev piJSONEvent
		if err := json.Unmarshal(trimmed, &ev); err == nil && ev.Type == "message_end" && ev.Message.Role == "assistant" {
			if len(ev.Message.Content) > 0 {
				var blocks []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if err := json.Unmarshal(ev.Message.Content, &blocks); err == nil {
					for _, blk := range blocks {
						if m := needFileRegex.FindStringSubmatch(blk.Text); len(m) > 1 {
							return strings.TrimSpace(m[1])
						}
					}
				}
				var plain string
				if err := json.Unmarshal(ev.Message.Content, &plain); err == nil {
					if m := needFileRegex.FindStringSubmatch(plain); len(m) > 1 {
						return strings.TrimSpace(m[1])
					}
				}
			}
		}
		return ""
	}
	if m := needFileRegex.FindStringSubmatch(string(trimmed)); len(m) > 1 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// ClassifyFailureReason categorizes a worker/gate error string for retry handoff context.
func ClassifyFailureReason(lastErr string) string {
	lower := strings.ToLower(lastErr)
	switch {
	case strings.TrimSpace(lower) == "":
		return ""
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return "timeout"
	case strings.Contains(lower, "out-of-scope") || strings.Contains(lower, "need_file"):
		return "out-of-scope"
	case strings.Contains(lower, "loop detected"):
		return "loop"
	case strings.Contains(lower, "undefined:") || strings.Contains(lower, "syntax error") || strings.Contains(lower, "cannot use") || strings.Contains(lower, "compile") || strings.Contains(lower, "tsc "):
		return "compile"
	case strings.Contains(lower, "fail") || strings.Contains(lower, "targeted_check"):
		return "test"
	default:
		return "gate"
	}
}

// ExtractPiUsage parses usage metrics from a pi JSONL message_end event.
func ExtractPiUsage(line []byte) (UsageMetrics, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return UsageMetrics{}, false
	}
	var ev piJSONEvent
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		return UsageMetrics{}, false
	}
	if ev.Type != "message_end" || ev.Message.Role != "assistant" || ev.Message.Usage == nil {
		return UsageMetrics{}, false
	}
	u := ev.Message.Usage
	return UsageMetrics{
		Input:      u.Input,
		Output:     u.Output,
		CacheRead:  u.CacheRead,
		CacheWrite: u.CacheWrite,
		Cost:       u.Cost.Total,
	}, true
}

// FormatPiJSONEvent formats a pi JSONL line into a human-readable milestone and optional model error.
func FormatPiJSONEvent(taskID string, line []byte) (milestone string, modelErr string, ok bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", "", false
	}
	var ev piJSONEvent
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		return "", "", false
	}
	switch ev.Type {
	case "tool_execution_start":
		target := SummarizeToolArgs(ev.Args)
		if target != "" {
			return fmt.Sprintf("[%s] -> %s: %s", taskID, ev.ToolName, target), "", true
		}
		return fmt.Sprintf("[%s] -> %s", taskID, ev.ToolName), "", true
	case "tool_execution_end":
		if ev.IsError {
			return fmt.Sprintf("[%s] !! %s failed (%.0fms)", taskID, ev.ToolName, ev.DurationMs), "", true
		}
		if ev.ToolName == "bash" || ev.ToolName == "run_checks" {
			return fmt.Sprintf("[%s] <- %s ok (%.0fms)", taskID, ev.ToolName, ev.DurationMs), "", true
		}
		return "", "", false
	case "message_end":
		if ev.Message.Role == "assistant" && (ev.Message.StopReason == "error" || strings.TrimSpace(ev.Message.ErrorMessage) != "") {
			msg := strings.TrimSpace(ev.Message.ErrorMessage)
			if msg == "" {
				msg = "assistant stopped with error"
			}
			return fmt.Sprintf("[%s] !! model error: %s", taskID, TruncateOneLine(msg, 100)), msg, true
		}
		return "", "", false
	default:
		return "", "", false
	}
}

// SummarizeToolArgs extracts a short target summary from JSON tool arguments.
func SummarizeToolArgs(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, key := range []string{"command", "path", "file_path", "query"} {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return TruncateOneLine(v, 80)
		}
	}
	if paths, ok := m["paths"].([]any); ok && len(paths) > 0 {
		var strs []string
		for _, p := range paths {
			if s, ok := p.(string); ok {
				strs = append(strs, s)
			}
		}
		if len(strs) > 0 {
			return TruncateOneLine(strings.Join(strs, ", "), 80)
		}
	}
	return ""
}

// TruncateOneLine collapses whitespace and truncates s to maxLen characters.
func TruncateOneLine(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxLen || maxLen < 4 {
		return s
	}
	return s[:maxLen-3] + "..."
}

// RotateLogIfNeeded rotates logPath to logPath.1 when its size >= maxBytes.
func RotateLogIfNeeded(logPath string, maxBytes int64) error {
	if maxBytes <= 0 {
		return nil
	}
	info, err := os.Stat(logPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Size() < maxBytes {
		return nil
	}
	return os.Rename(logPath, logPath+".1")
}

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
}

// RunPiWorkerWithProgressSandbox executes a headless `pi` worker with idle timeout,
// loop detection, NEED_FILE detection, log rotation, and optional OS sandboxing.
func RunPiWorkerWithProgressSandbox(
	ctx context.Context,
	wtDir string,
	repoRoot string,
	model string,
	thinking string,
	prompt string,
	env []string,
	taskID string,
	attempt int,
	maxAttempts int,
	idleTimeout time.Duration,
	sandbox bool,
	onMilestone func(string),
) (string, UsageMetrics, error) {
	var totalUsage UsageMetrics
	workerCtx, workerCancel := context.WithCancelCause(ctx)
	defer workerCancel(nil)

	cmd, sbErr := WrapSandboxCmd(workerCtx, wtDir, sandbox, "pi", "-p", "--no-session", "--mode", "json", "--model", model, "--thinking", thinking, prompt)
	if sbErr != nil {
		return "", totalUsage, sbErr
	}
	cmd.Dir = wtDir
	cmd.Env = env
	configureProcessGroup(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", totalUsage, fmt.Errorf("stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	logDir := filepath.Join(repoRoot, ".agents", "logs")
	var logFile *os.File
	if mkErr := os.MkdirAll(logDir, 0o755); mkErr == nil {
		logPath := filepath.Join(logDir, taskID+".log")
		_ = RotateLogIfNeeded(logPath, MaxTaskLogBytes)
		if f, fErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); fErr == nil {
			logFile = f
			_, _ = fmt.Fprintf(logFile, "=== Attempt %d/%d (model=%s, thinking=%s) ===\n", attempt, maxAttempts, model, thinking)
			defer logFile.Close()
		}
	}

	if err := cmd.Start(); err != nil {
		return "", totalUsage, fmt.Errorf("start pi: %w", err)
	}

	activityCh := make(chan struct{}, 1)
	doneCh := make(chan struct{})
	if idleTimeout > 0 {
		go func() {
			timer := time.NewTimer(idleTimeout)
			defer timer.Stop()
			for {
				select {
				case <-doneCh:
					return
				case <-ctx.Done():
					return
				case <-activityCh:
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(idleTimeout)
				case <-timer.C:
					workerCancel(fmt.Errorf("worker idle timeout after %s with no output", idleTimeout))
					return
				}
			}
		}()
	}

	var lastModelErr string
	var scopeReq string
	var loopDet ToolLoopDetector
	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		select {
		case activityCh <- struct{}{}:
		default:
		}
		line := scanner.Bytes()
		if logFile != nil {
			_, _ = logFile.Write(line)
			_, _ = logFile.WriteString("\n")
		}
		if u, hasUsage := ExtractPiUsage(line); hasUsage {
			totalUsage.Add(u)
		}
		if req := ExtractNeedFileRequest(line); req != "" {
			scopeReq = req
			workerCancel(fmt.Errorf("%w: %s", ErrScopeExpansion, req))
			break
		}
		if loopErr := loopDet.Observe(line); loopErr != nil {
			workerCancel(loopErr)
			break
		}
		milestone, modelErr, ok := FormatPiJSONEvent(taskID, line)
		if modelErr != "" {
			lastModelErr = modelErr
		}
		if ok {
			fmt.Println(milestone)
			if onMilestone != nil {
				onMilestone(milestone)
			}
		}
	}
	close(doneCh)
	scanErr := scanner.Err()
	waitErr := cmd.Wait()

	if stderrBuf.Len() > 0 && logFile != nil {
		_, _ = fmt.Fprintf(logFile, "--- stderr ---\n%s\n", stderrBuf.String())
	}

	if scopeReq != "" {
		return scopeReq, totalUsage, ErrScopeExpansion
	}

	if waitErr != nil {
		detail := strings.TrimSpace(stderrBuf.String())
		if cause := context.Cause(workerCtx); cause != nil && ctx.Err() == nil {
			if detail != "" {
				detail += "\n"
			}
			detail += cause.Error()
			return detail, totalUsage, cause
		}
		if lastModelErr != "" {
			if detail != "" {
				detail += "\n"
			}
			detail += lastModelErr
		}
		if detail == "" && logFile != nil {
			detail = "see .agents/logs/" + taskID + ".log"
		}
		return detail, totalUsage, waitErr
	}
	if scanErr != nil && !errors.Is(scanErr, io.EOF) {
		return stderrBuf.String(), totalUsage, fmt.Errorf("read pi json stream: %w", scanErr)
	}
	return "", totalUsage, nil
}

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

type piUsageJSON struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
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

func parsePiJSONEvent(line []byte) (piJSONEvent, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return piJSONEvent{}, false
	}
	var ev piJSONEvent
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		return piJSONEvent{}, false
	}
	return ev, true
}

// Observe inspects a single JSONL event line and returns an error when a failure loop is detected.
func (d *ToolLoopDetector) Observe(line []byte) error {
	ev, ok := parsePiJSONEvent(line)
	if !ok {
		return nil
	}
	var target string
	if ev.Type == "tool_execution_start" {
		target = SummarizeToolArgs(ev.Args)
	}
	return d.observeEvent(&ev, target)
}

// ObserveToolResult tracks consecutive failing tool calls for non-pi structured runners.
func (d *ToolLoopDetector) ObserveToolResult(toolName, toolTarget string, isError bool) error {
	if toolName != "" {
		d.lastToolName = toolName
		d.lastToolTarget = toolTarget
	}
	if !isError {
		d.consecutiveErrors = 0
		d.lastFailedKey = ""
		d.consecutiveSameFails = 0
		return nil
	}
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
	return nil
}

func (d *ToolLoopDetector) observeEvent(ev *piJSONEvent, toolTarget string) error {
	switch ev.Type {
	case "tool_execution_start":
		d.lastToolName = ev.ToolName
		d.lastToolTarget = toolTarget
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
		ev, ok := parsePiJSONEvent(trimmed)
		if !ok {
			return ""
		}
		return extractNeedFileFromEvent(&ev)
	}
	if m := needFileRegex.FindStringSubmatch(string(trimmed)); len(m) > 1 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func extractNeedFileFromEvent(ev *piJSONEvent) string {
	if ev.Type != "message_end" || ev.Message.Role != "assistant" || len(ev.Message.Content) == 0 {
		return ""
	}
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
	return ""
}

// ClassifyFailureReason categorizes a worker/gate error string for retry handoff context.
func ClassifyFailureReason(lastErr string) string {
	lower := strings.ToLower(lastErr)
	switch {
	case strings.TrimSpace(lower) == "":
		return ""
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out") || strings.Contains(lower, "deadline exceeded"):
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

// IsNonRetryableError reports whether a worker invocation failed due to a fatal environment,
// binary, authentication, or CLI configuration error where retrying the same runner will not help.
func IsNonRetryableError(workerOut string, runErr error) (string, bool) {
	if runErr == nil {
		return "", false
	}
	if errors.Is(runErr, exec.ErrNotFound) {
		return "missing_binary", true
	}
	combined := strings.ToLower(runErr.Error() + "\n" + workerOut)
	switch {
	case strings.Contains(combined, "executable file not found") || strings.Contains(combined, "command not found"):
		return "missing_binary", true
	case strings.Contains(combined, "unknown runner"):
		return "unknown_runner", true
	case strings.Contains(combined, "invalid api key") ||
		strings.Contains(combined, "authentication failed") ||
		strings.Contains(combined, "not authenticated") ||
		strings.Contains(combined, "401 unauthorized") ||
		strings.Contains(combined, "403 forbidden") ||
		strings.Contains(combined, "please login"):
		return "auth_failure", true
	case strings.Contains(combined, "unknown flag") ||
		strings.Contains(combined, "unrecognized option") ||
		strings.Contains(combined, "invalid model"):
		return "invalid_config", true
	default:
		return "", false
	}
}

// ExtractPiUsage parses usage metrics from a pi JSONL message_end event.
func ExtractPiUsage(line []byte) (UsageMetrics, bool) {
	ev, ok := parsePiJSONEvent(line)
	if !ok {
		return UsageMetrics{}, false
	}
	return extractPiUsageFromEvent(&ev)
}

func extractPiUsageFromEvent(ev *piJSONEvent) (UsageMetrics, bool) {
	if ev.Type != "message_end" || ev.Message.Role != "assistant" || ev.Message.Usage == nil {
		return UsageMetrics{}, false
	}
	u := ev.Message.Usage
	return UsageMetrics{
		Input:      u.Input,
		Output:     u.Output,
		CacheRead:  u.CacheRead,
		CacheWrite: u.CacheWrite,
	}, true
}

// FormatPiJSONEvent formats a pi JSONL line into a human-readable milestone and optional model error.
func FormatPiJSONEvent(taskID string, line []byte) (milestone string, modelErr string, ok bool) {
	ev, parsed := parsePiJSONEvent(line)
	if !parsed {
		return "", "", false
	}
	var target string
	if ev.Type == "tool_execution_start" {
		target = SummarizeToolArgs(ev.Args)
	}
	return formatPiJSONEventParsed(taskID, &ev, target)
}

func formatPiJSONEventParsed(taskID string, ev *piJSONEvent, toolTarget string) (milestone string, modelErr string, ok bool) {
	switch ev.Type {
	case "tool_execution_start":
		if toolTarget != "" {
			return fmt.Sprintf("[%s] -> %s: %s", taskID, ev.ToolName, toolTarget), "", true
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

func processPiLine(taskID string, line []byte, loopDet *ToolLoopDetector, totalUsage *UsageMetrics) (scopeReq string, loopErr error, milestone string, modelErr string, ok bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return "", nil, "", "", false
	}
	if trimmed[0] != '{' {
		if m := needFileRegex.FindStringSubmatch(string(trimmed)); len(m) > 1 {
			return strings.TrimSpace(m[1]), nil, "", "", false
		}
		return "", nil, "", "", false
	}
	ev, parsed := parsePiJSONEvent(trimmed)
	if !parsed {
		return "", nil, "", "", false
	}
	if u, hasUsage := extractPiUsageFromEvent(&ev); hasUsage {
		totalUsage.Add(u)
	}
	if req := extractNeedFileFromEvent(&ev); req != "" {
		return req, nil, "", "", false
	}
	var toolTarget string
	if ev.Type == "tool_execution_start" {
		toolTarget = SummarizeToolArgs(ev.Args)
	}
	if err := loopDet.observeEvent(&ev, toolTarget); err != nil {
		return "", err, "", "", false
	}
	milestone, modelErr, ok = formatPiJSONEventParsed(taskID, &ev, toolTarget)
	return "", nil, milestone, modelErr, ok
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

const defaultWorkerKillGrace = 5 * time.Second

func configureProcessGroup(cmd *exec.Cmd) {
	configureProcessGroupWithGrace(cmd, defaultWorkerKillGrace)
}

func configureProcessGroupWithGrace(cmd *exec.Cmd, grace time.Duration) {
	if grace <= 0 {
		grace = defaultWorkerKillGrace
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
		return nil
	}
	cmd.WaitDelay = grace + time.Second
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
		req, loopErr, milestone, modelErr, ok := processPiLine(taskID, line, &loopDet, &totalUsage)
		if req != "" {
			scopeReq = req
			workerCancel(fmt.Errorf("%w: %s", ErrScopeExpansion, req))
			break
		}
		if loopErr != nil {
			workerCancel(loopErr)
			break
		}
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

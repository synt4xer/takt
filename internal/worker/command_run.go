package worker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// CommandAdapter is a reusable WorkerAdapter for generic CLI agents (opencode, commandcode, kiro, kilo, cursor, claude, codex, or custom).
type CommandAdapter struct {
	AdapterName string
	Binary      string
	Spec        RunnerSpec
	ArgsBuilder func(req RunRequest) []string
}

// Name returns the adapter's registered name.
func (c *CommandAdapter) Name() string { return c.AdapterName }

// BinaryName returns the executable name configured on Spec or Binary.
func (c *CommandAdapter) BinaryName() string {
	if strings.TrimSpace(c.Spec.Binary) != "" {
		return strings.TrimSpace(c.Spec.Binary)
	}
	return strings.TrimSpace(c.Binary)
}

// ToolGuidance returns any runner-specific tool usage guidance configured on Spec.
func (c *CommandAdapter) ToolGuidance() string {
	return strings.TrimSpace(c.Spec.ToolGuidance)
}

// Run executes the configured CLI runner with timeout, idle watchdog, sandboxing, and stream parsing.
func (c *CommandAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	start := time.Now()
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	workerCtx, workerCancel := context.WithCancelCause(ctx)
	defer workerCancel(nil)

	cmd, binary, killGrace, err := c.prepareCommand(workerCtx, req)
	if err != nil {
		return RunResult{Duration: time.Since(start)}, err
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return RunResult{Duration: time.Since(start)}, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return RunResult{Duration: time.Since(start)}, fmt.Errorf("stderr pipe: %w", err)
	}

	logFile := c.openRunLog(req)
	if logFile != nil {
		defer logFile.Close()
	}

	if err := cmd.Start(); err != nil {
		return RunResult{Duration: time.Since(start)}, fmt.Errorf("start %s (%s): %w", c.AdapterName, binary, err)
	}

	stopEscalation := startKillEscalation(workerCtx, cmd, killGrace)
	activityCh, stopIdle := startIdleMonitor(ctx, req.IdleTimeout, workerCancel)
	lineCh := streamPipes(stdoutPipe, stderrPipe)

	collector := newRunOutputCollector(req, c.Spec, logFile, activityCh, workerCancel)
	for sl := range lineCh {
		collector.consumeLine(sl)
	}

	stopIdle()
	waitErr := cmd.Wait()
	stopEscalation()

	return finalizeRunResult(ctx, workerCtx, req, c.AdapterName, start, collector, waitErr)
}

func (c *CommandAdapter) prepareCommand(workerCtx context.Context, req RunRequest) (*exec.Cmd, string, time.Duration, error) {
	binary := c.BinaryName()
	if binary == "" {
		return nil, "", 0, fmt.Errorf("runner %q has empty binary", c.AdapterName)
	}

	var args []string
	var useStdin bool
	if c.ArgsBuilder != nil {
		args = c.ArgsBuilder(req)
	} else {
		args, useStdin = c.Spec.BuildArgs(req, req.AuditMode)
	}

	cmd, sbErr := WrapSandboxCmdWithWriteDirs(workerCtx, req.WorkDir, req.Sandbox, c.Spec.SandboxWriteDirs, binary, args...)
	if sbErr != nil {
		return nil, "", 0, sbErr
	}
	cmd.Dir = req.WorkDir

	killGrace := req.KillGrace
	if killGrace <= 0 {
		killGrace = defaultWorkerKillGrace
	}
	configureProcessGroupWithGrace(cmd, killGrace)

	cmd.Env = c.buildWorkerEnv(req.Env, req.ExcludeRules, req.ForceInlineRules)
	if useStdin {
		cmd.Stdin = strings.NewReader(req.Prompt)
	}
	return cmd, binary, killGrace, nil
}

func (c *CommandAdapter) buildWorkerEnv(reqEnv, excludeRules, forceInlineRules []string) []string {
	baseEnv := reqEnv
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	sanitized := SanitizeWorkerEnv(baseEnv, excludeRules, forceInlineRules)
	if len(c.Spec.EnvAllow) > 0 {
		allowedSet := make(map[string]bool, len(c.Spec.EnvAllow))
		for _, k := range c.Spec.EnvAllow {
			if upper := strings.ToUpper(strings.TrimSpace(k)); upper != "" && !deniedWorkerEnvExact[upper] {
				allowedSet[upper] = true
			}
		}
		present := make(map[string]bool, len(sanitized))
		for _, entry := range sanitized {
			if eq := strings.IndexByte(entry, '='); eq > 0 {
				present[strings.ToUpper(entry[:eq])] = true
			}
		}
		for _, src := range [][]string{baseEnv, os.Environ()} {
			for _, entry := range src {
				eq := strings.IndexByte(entry, '=')
				if eq <= 0 {
					continue
				}
				upper := strings.ToUpper(entry[:eq])
				if allowedSet[upper] && !present[upper] {
					sanitized = append(sanitized, entry)
					present[upper] = true
				}
			}
		}
	}
	return MergeWorkerEnv(sanitized, c.Spec.Env)
}

func (c *CommandAdapter) openRunLog(req RunRequest) *os.File {
	if req.LogPath == "" {
		return nil
	}
	_ = os.MkdirAll(filepath.Dir(req.LogPath), 0o755)
	_ = RotateLogIfNeeded(req.LogPath, MaxTaskLogBytes)
	f, err := os.OpenFile(req.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil
	}
	if req.Attempt > 0 && req.MaxAttempts > 0 {
		_, _ = fmt.Fprintf(f, "=== Attempt %d/%d (runner=%s, model=%s, thinking=%s) ===\n", req.Attempt, req.MaxAttempts, c.AdapterName, req.Model, req.Thinking)
	}
	return f
}

func startKillEscalation(workerCtx context.Context, cmd *exec.Cmd, killGrace time.Duration) func() {
	waitDone := make(chan struct{})
	stopEscalation := context.AfterFunc(workerCtx, func() {
		timer := time.NewTimer(killGrace)
		defer timer.Stop()
		select {
		case <-waitDone:
			return
		case <-timer.C:
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		}
	})
	return func() {
		close(waitDone)
		stopEscalation()
	}
}

func startIdleMonitor(ctx context.Context, idleTimeout time.Duration, workerCancel context.CancelCauseFunc) (chan struct{}, func()) {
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
	return activityCh, func() { close(doneCh) }
}

type streamLine struct {
	text     string
	isStderr bool
}

func streamPipes(stdout, stderr io.Reader) <-chan streamLine {
	lineCh := make(chan streamLine, 64)
	var pipeWG sync.WaitGroup
	scanPipe := func(r io.Reader, isStderr bool) {
		defer pipeWG.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
		for sc.Scan() {
			lineCh <- streamLine{text: sc.Text(), isStderr: isStderr}
		}
	}
	pipeWG.Add(2)
	go scanPipe(stdout, false)
	go scanPipe(stderr, true)
	go func() {
		pipeWG.Wait()
		close(lineCh)
	}()
	return lineCh
}

type runOutputCollector struct {
	req          RunRequest
	spec         RunnerSpec
	outFormat    string
	logFile      *os.File
	activityCh   chan<- struct{}
	workerCancel context.CancelCauseFunc

	rawBuf       strings.Builder
	assistantBuf strings.Builder
	totalUsage   UsageMetrics
	loopDet      ToolLoopDetector
	scopeReq     string
	lastModelErr string
	toolCalls    []string
	touchedFiles []string
	seenTools    map[string]bool
	seenFiles    map[string]bool
}

func newRunOutputCollector(req RunRequest, spec RunnerSpec, logFile *os.File, activityCh chan<- struct{}, workerCancel context.CancelCauseFunc) *runOutputCollector {
	return &runOutputCollector{
		req:          req,
		spec:         spec,
		outFormat:    strings.ToLower(strings.TrimSpace(spec.OutputFormat)),
		logFile:      logFile,
		activityCh:   activityCh,
		workerCancel: workerCancel,
		seenTools:    make(map[string]bool),
		seenFiles:    make(map[string]bool),
	}
}

func (o *runOutputCollector) consumeLine(sl streamLine) {
	select {
	case o.activityCh <- struct{}{}:
	default:
	}
	if o.logFile != nil {
		if sl.isStderr {
			_, _ = o.logFile.WriteString("[stderr] " + sl.text + "\n")
		} else {
			_, _ = o.logFile.WriteString(sl.text + "\n")
		}
	}
	appendLine(&o.rawBuf, sl.text)

	if o.outFormat == OutputFormatPiJSONL && !sl.isStderr {
		o.consumePiLine(sl.text)
		return
	}
	if o.outFormat == OutputFormatJSONLines && !sl.isStderr && o.consumeJSONLine(sl.text) {
		return
	}
	o.consumePlainLine(sl)
}

func (o *runOutputCollector) consumePiLine(text string) {
	reqFile, loopErr, milestone, modelErr, txt, ok := processPiLine(o.req.TaskID, []byte(text), &o.loopDet, &o.totalUsage)
	if txt != "" {
		appendLine(&o.assistantBuf, txt)
	}
	if reqFile != "" {
		o.triggerScopeExpansion(reqFile)
		return
	}
	if loopErr != nil {
		o.workerCancel(loopErr)
		return
	}
	if modelErr != "" {
		o.lastModelErr = modelErr
	}
	if ok && o.req.OnProgress != nil {
		o.req.OnProgress(milestone)
	}
}

func (o *runOutputCollector) consumeJSONLine(text string) bool {
	ev := ParseStructuredJSONLine([]byte(text), o.spec.OutputParser, &o.totalUsage)
	if ev.Text == "" && ev.Milestone == "" && ev.ModelErr == "" && ev.ToolName == "" && ev.FilePath == "" {
		return false
	}
	if ev.ModelErr != "" {
		o.lastModelErr = ev.ModelErr
	}
	if ev.ToolName != "" && !o.seenTools[ev.ToolName] {
		o.seenTools[ev.ToolName] = true
		o.toolCalls = append(o.toolCalls, ev.ToolName)
	}
	if ev.FilePath != "" && !o.seenFiles[ev.FilePath] {
		o.seenFiles[ev.FilePath] = true
		o.touchedFiles = append(o.touchedFiles, ev.FilePath)
	}
	if ev.ToolName != "" || ev.ModelErr != "" {
		if loopErr := o.loopDet.ObserveToolResult(ev.ToolName, ev.FilePath, ev.ModelErr != ""); loopErr != nil {
			o.workerCancel(loopErr)
			return true
		}
	}
	if ev.Text != "" {
		appendLine(&o.assistantBuf, ev.Text)
		if reqFile := ExtractNeedFileRequest([]byte(ev.Text)); reqFile != "" {
			o.triggerScopeExpansion(reqFile)
			return true
		}
	}
	if ev.Milestone != "" && o.req.OnProgress != nil {
		o.req.OnProgress(ev.Milestone)
	}
	return true
}

func (o *runOutputCollector) consumePlainLine(sl streamLine) {
	if reqFile := ExtractNeedFileRequest([]byte(sl.text)); reqFile != "" {
		o.triggerScopeExpansion(reqFile)
		return
	}
	if !sl.isStderr {
		appendLine(&o.assistantBuf, sl.text)
	}
	if o.req.OnProgress != nil {
		trimmed := strings.TrimSpace(sl.text)
		if trimmed != "" {
			if len(trimmed) > 100 {
				trimmed = trimmed[:100] + "..."
			}
			o.req.OnProgress(trimmed)
		}
	}
}

func (o *runOutputCollector) triggerScopeExpansion(reqFile string) {
	o.scopeReq = reqFile
	o.workerCancel(fmt.Errorf("%w: %s", ErrScopeExpansion, reqFile))
}

func appendLine(buf *strings.Builder, line string) {
	if buf.Len() > 0 {
		buf.WriteByte('\n')
	}
	buf.WriteString(line)
}

func finalizeRunResult(
	ctx context.Context,
	workerCtx context.Context,
	req RunRequest,
	adapterName string,
	start time.Time,
	collector *runOutputCollector,
	waitErr error,
) (RunResult, error) {
	res := RunResult{
		RawOutput:     collector.rawBuf.String(),
		AssistantText: collector.assistantBuf.String(),
		Usage:         collector.totalUsage,
		Duration:      time.Since(start),
		ToolCalls:     collector.toolCalls,
		TouchedFiles:  collector.touchedFiles,
	}
	if res.AssistantText == "" {
		res.AssistantText = res.RawOutput
	}

	if collector.scopeReq != "" {
		return res, fmt.Errorf("%w: %s", ErrScopeExpansion, collector.scopeReq)
	}
	if cause := context.Cause(workerCtx); cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
		return res, cause
	}
	if waitErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if req.Timeout > 0 {
				return res, fmt.Errorf("%s timeout after %s: %w", adapterName, req.Timeout, ctx.Err())
			}
			return res, fmt.Errorf("%s timeout: %w", adapterName, ctx.Err())
		}
		if collector.lastModelErr != "" {
			return res, fmt.Errorf("%s failed: %s", adapterName, collector.lastModelErr)
		}
		if req.LogPath != "" {
			return res, fmt.Errorf("%s exited with error: %w (see %s)", adapterName, waitErr, req.LogPath)
		}
		return res, fmt.Errorf("%s exited with error: %w", adapterName, waitErr)
	}
	if collector.lastModelErr != "" {
		return res, fmt.Errorf("%s model error: %s", adapterName, collector.lastModelErr)
	}
	return res, nil
}

package scheduler

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/vcs"
	"github.com/synt4xer/takt/internal/worker"
)

const (
	ControlActionApproveScope = "approve-scope"
	ControlActionRetry        = "retry"
	ControlActionPause        = "pause"
	ControlActionResume       = "resume"
)

const controlMaxTokensEnv = "TAKT_MAX_TOKENS"

// ControlCommand is one NDJSON line in .agents/control.jsonl. Fields TaskID,
// File (aliases: path) select the target task/file; Timestamp is informational.
type ControlCommand struct {
	Action    string   `json:"action"`
	TaskID    string   `json:"task_id,omitempty"`
	Task      string   `json:"task,omitempty"`
	File      string   `json:"file,omitempty"`
	Path      string   `json:"path,omitempty"`
	Files     []string `json:"files,omitempty"`
	Timestamp string   `json:"timestamp,omitempty"`
}

func (c ControlCommand) normalized() ControlCommand {
	c.Action = strings.ToLower(strings.TrimSpace(c.Action))
	if c.TaskID == "" {
		c.TaskID = strings.TrimSpace(c.Task)
	}
	if c.File == "" {
		c.File = strings.TrimSpace(c.Path)
	}
	if len(c.Files) == 0 && c.File != "" {
		c.Files = []string{c.File}
	}
	return c
}

func (c ControlCommand) Valid() bool {
	c = c.normalized()
	switch c.Action {
	case ControlActionApproveScope:
		return c.TaskID != "" && len(c.Files) > 0
	case ControlActionRetry:
		return c.TaskID != ""
	case ControlActionPause, ControlActionResume:
		return true
	default:
		return false
	}
}

// ControlFilePath returns the live control queue path for repoRoot.
func ControlFilePath(repoRoot string) string {
	return filepath.Join(repoRoot, ".agents", "control.jsonl")
}

// AppendControlCommand appends cmd as one NDJSON line. It is safe for concurrent callers:
// a single Write call under O_APPEND keeps lines intact. Use Process-wide file lock via
// append with a mutex keyed by path so in-process writers never interleave within a line.
var controlAppendLocks sync.Map // path -> *sync.Mutex

func lockForPath(path string) *sync.Mutex {
	mu, _ := controlAppendLocks.LoadOrStore(path, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

func AppendControlCommand(repoRoot string, cmd ControlCommand) error {
	cmd = cmd.normalized()
	if cmd.Timestamp == "" {
		cmd.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	path := ControlFilePath(repoRoot)
	mu := lockForPath(path)
	mu.Lock()
	defer mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	line, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	// single write
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return nil
}

// controlPoller tracks byte offset into control.jsonl and only returns complete lines.
type controlPoller struct {
	path   string
	offset int64
	mu     sync.Mutex
}

func newControlPoller(repoRoot string) *controlPoller {
	return &controlPoller{path: ControlFilePath(repoRoot)}
}

// Poll returns newly appended valid commands since last poll. Missing file => nil,0 reset.
// Incomplete trailing line (no newline) is not consumed; offset stays before it.
// If file truncated/rotated (size < offset), offset resets to 0.
func (p *controlPoller) Poll() ([]ControlCommand, error) {
	if p == nil || strings.TrimSpace(p.path) == "" {
		return nil, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := os.Open(p.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			p.offset = 0
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() < p.offset {
		p.offset = 0
	}
	if info.Size() == p.offset {
		return nil, nil
	}
	if _, err := f.Seek(p.offset, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	// Only consume up to last newline.
	lastNL := -1
	for i := len(data) - 1; i >= 0; i-- {
		if data[i] == '\n' {
			lastNL = i
			break
		}
	}
	if lastNL < 0 {
		return nil, nil
	}
	consumed := data[:lastNL+1]
	var cmds []ControlCommand
	scanner := bufio.NewScanner(strings.NewReader(string(consumed)))
	// allow long lines
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var cmd ControlCommand
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			continue
		}
		cmd = cmd.normalized()
		if cmd.Valid() {
			cmds = append(cmds, cmd)
		}
	}
	p.offset += int64(len(consumed))
	return cmds, nil
}

// controlState holds live pause flag.
type controlState struct {
	mu     sync.Mutex
	paused bool
}

func (s *controlState) setPaused(v bool) {
	s.mu.Lock()
	s.paused = v
	s.mu.Unlock()
}
func (s *controlState) isPaused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

// applyControlCommands applies commands to p under planMu (caller must hold planMu for
// plan mutation, or this func acquires saver flush). Returns paused state after.
// runningIdx: indexes currently running - never reset those (approve/retry on running is
// deferred? For safety, if running, skip status reset but still append file for approve).
// saver may be nil -> caller flushes.
func applyControlCommands(p *plan.Plan, cmds []ControlCommand, running map[int]bool, state *controlState) (changed bool) {
	// p already locked by caller when saver used? To avoid races, caller holds planMu.
	idxByID := make(map[string]int, len(p.Tasks))
	for i := range p.Tasks {
		idxByID[p.Tasks[i].ID] = i
	}
	for _, cmd := range cmds {
		cmd = cmd.normalized()
		switch cmd.Action {
		case ControlActionPause:
			state.setPaused(true)
			changed = true
		case ControlActionResume:
			state.setPaused(false)
			changed = true
		case ControlActionRetry:
			idx, ok := idxByID[cmd.TaskID]
			if !ok || running[idx] {
				continue
			}
			if p.Tasks[idx].Status == plan.StatusDone {
				continue
			}
			p.Tasks[idx].Status = plan.StatusTodo
			p.Tasks[idx].LastError = ""
			changed = true
		case ControlActionApproveScope:
			idx, ok := idxByID[cmd.TaskID]
			if !ok {
				continue
			}
			for _, raw := range cmd.Files {
				nf := vcs.NormalizeRelPath(raw)
				if nf == "" {
					continue
				}
				exists := false
				for _, wf := range p.Tasks[idx].WritableFiles {
					if vcs.NormalizeRelPath(wf) == nf {
						exists = true
						break
					}
				}
				if !exists {
					p.Tasks[idx].WritableFiles = append(p.Tasks[idx].WritableFiles, nf)
					changed = true
				}
			}
			if !running[idx] && p.Tasks[idx].Status != plan.StatusDone && p.Tasks[idx].Status != plan.StatusInProgress {
				// per spec: resetting task TODO (specifically blocked)
				if p.Tasks[idx].Status == plan.StatusBlocked || p.Tasks[idx].Status == plan.StatusGatePassed || p.Tasks[idx].Status == plan.StatusIntegrateFailed {
					p.Tasks[idx].Status = plan.StatusTodo
					p.Tasks[idx].LastError = ""
					changed = true
				}
			}
		}
	}
	return changed
}

// tokenBudget tracks cumulative tokens across tasks.
type tokenBudget struct {
	mu       sync.Mutex
	limit    int64
	used     int64
	exceeded bool
}

func newTokenBudget(limit int64) *tokenBudget { return &tokenBudget{limit: limit} }

func (b *tokenBudget) add(u worker.UsageMetrics) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used += telemetry.TotalTokens(u)
	if b.limit > 0 && b.used >= b.limit {
		b.exceeded = true
	}
}
func (b *tokenBudget) exhausted() bool {
	if b == nil || b.limit <= 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used >= b.limit
}
func (b *tokenBudget) Used() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Options carries scheduler options that are not part of RunConfig (retry.go).
type Options struct {
	MaxTokens int64
}
type maxTokensCtxKey struct{}

func withMaxTokens(ctx context.Context, n int64) context.Context {
	if n <= 0 {
		return ctx
	}
	return context.WithValue(ctx, maxTokensCtxKey{}, n)
}
func maxTokensFromContext(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	if v, ok := ctx.Value(maxTokensCtxKey{}).(int64); ok {
		return v
	}
	return 0
}

// EffectiveMaxTokens resolves the token budget: explicit Options win, then a
// budget carried on ctx (WithMaxTokens), then the TAKT_MAX_TOKENS env var.
// RunConfig lives in retry.go, outside this task's writable files, so the
// budget reaches RunDAG through ctx/env instead of a RunConfig field.
func EffectiveMaxTokens(opts Options, ctx context.Context) int64 {
	if opts.MaxTokens > 0 {
		return opts.MaxTokens
	}
	if n := maxTokensFromContext(ctx); n > 0 {
		return n
	}
	if raw := strings.TrimSpace(os.Getenv(controlMaxTokensEnv)); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// WithMaxTokens returns a context carrying the token budget for RunDAG.
func WithMaxTokens(ctx context.Context, n int64) context.Context { return withMaxTokens(ctx, n) }

var controlPollInterval = 100 * time.Millisecond

func resolveMaxTokens(ctx context.Context, _ RunConfig) int64 {
	return EffectiveMaxTokens(Options{}, ctx)
}

var errMaxTokensExceeded = errors.New("max tokens budget exceeded")

func errMaxTokens(limit, used int64) error {
	return fmt.Errorf("%w: cumulative tokens %d >= max-tokens %d", errMaxTokensExceeded, used, limit)
}

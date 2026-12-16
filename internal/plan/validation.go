package plan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/synt4xer/takt/internal/vcs"
)

const (
	DefaultModel = "9router/cmc/deepseek/deepseek-v4.1-flash"
	MaxAttempts  = 3
)

var (
	DefaultExcludeRules     = []string{"communication-protocol.md", "git-workflow.md"}
	DefaultForceInlineRules = []string{"debugging-protocol.md", "engineering-preferences.md", "security-hygiene.md"}

	branchNameRegex    = regexp.MustCompile(`^(feat|fix|refactor|docs|test|chore)/[a-z0-9-]+$`)
	forbiddenTermRegex = regexp.MustCompile(`(?i)\b(plan|phase|p0|p1|p2|batch|sprint|wave|step)\b`)
)

// WavePlan groups task indices by wave number in sorted wave order.
type WavePlan struct {
	Order  []int
	ByWave map[int][]int
}

// LoadPlan reads a plan JSON file without repo config defaults.
func LoadPlan(planPath string) (*Plan, error) {
	return LoadPlanForRepo("", planPath)
}

// LoadPlanForRepo reads a plan JSON file and applies .agents/orchestrator.json and built-in defaults.
func LoadPlanForRepo(repoRoot, planPath string) (*Plan, error) {
	data, err := os.ReadFile(planPath)
	if err != nil {
		return nil, fmt.Errorf("read plan %q: %w", planPath, err)
	}
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("parse plan %q: %w", planPath, err)
	}
	rc, err := LoadRepoConfig(repoRoot)
	if err != nil {
		return nil, err
	}
	ApplyRepoConfigDefaults(&p, rc)
	if strings.TrimSpace(p.Model) == "" {
		p.Model = DefaultModel
	}
	if len(p.ExcludeRules) == 0 {
		p.ExcludeRules = append([]string(nil), DefaultExcludeRules...)
	}
	if len(p.ForceInlineRules) == 0 {
		p.ForceInlineRules = append([]string(nil), DefaultForceInlineRules...)
	}
	return &p, nil
}

// SavePlan atomically writes p to planPath.
func SavePlan(planPath string, p *Plan) error {
	data, err := marshalPlanJSON(p)
	if err != nil {
		return err
	}
	return writePlanBytes(planPath, data)
}

func marshalPlanJSON(p *Plan) ([]byte, error) {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal plan: %w", err)
	}
	return append(data, '\n'), nil
}

func writePlanBytes(planPath string, data []byte) error {
	dir := filepath.Dir(planPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir plan dir: %w", err)
	}
	tmpFile, err := os.CreateTemp(dir, ".plan-*.tmp")
	if err != nil {
		return fmt.Errorf("create plan tmp: %w", err)
	}
	tmpName := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write plan tmp: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close plan tmp: %w", err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("chmod plan tmp: %w", err)
	}
	if err := os.Rename(tmpName, planPath); err != nil {
		return fmt.Errorf("rename plan tmp: %w", err)
	}
	cleanup = false
	return nil
}

// PlanSaver coalesces frequent PLAN.json writes with a debounce window while supporting
// immediate synchronous flushes for terminal task states and shutdown.
type PlanSaver struct {
	planPath string
	debounce time.Duration

	mu         sync.Mutex
	pending    []byte
	dirty      bool
	closed     bool
	writes     int
	notifyCh   chan struct{}
	flushReqCh chan chan error
	stopCh     chan struct{}
	doneCh     chan struct{}
	closeOnce  sync.Once
}

// NewPlanSaver creates and starts a background coalescing writer for planPath.
func NewPlanSaver(planPath string, debounce time.Duration) *PlanSaver {
	if debounce <= 0 {
		debounce = 150 * time.Millisecond
	}
	ps := &PlanSaver{
		planPath:   planPath,
		debounce:   debounce,
		notifyCh:   make(chan struct{}, 1),
		flushReqCh: make(chan chan error),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
	go ps.loop()
	return ps
}

func (ps *PlanSaver) loop() {
	defer close(ps.doneCh)
	var timer *time.Timer
	var timerC <-chan time.Time
	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer = nil
			timerC = nil
		}
	}

	for {
		select {
		case <-ps.notifyCh:
			if timer == nil {
				timer = time.NewTimer(ps.debounce)
				timerC = timer.C
			}
		case <-timerC:
			stopTimer()
			_ = ps.writePending()
		case ack := <-ps.flushReqCh:
			stopTimer()
			ack <- ps.writePending()
		case <-ps.stopCh:
			stopTimer()
			_ = ps.writePending()
			return
		}
	}
}

func (ps *PlanSaver) writePending() error {
	ps.mu.Lock()
	if !ps.dirty {
		ps.mu.Unlock()
		return nil
	}
	data := ps.pending
	ps.pending = nil
	ps.dirty = false
	ps.mu.Unlock()

	if err := writePlanBytes(ps.planPath, data); err != nil {
		return err
	}
	ps.mu.Lock()
	ps.writes++
	ps.mu.Unlock()
	return nil
}

// MarkDirty snapshots p and schedules a debounced atomic write to disk.
func (ps *PlanSaver) MarkDirty(p *Plan) error {
	if p == nil {
		return nil
	}
	data, err := marshalPlanJSON(p)
	if err != nil {
		return err
	}
	ps.mu.Lock()
	closed := ps.closed
	if !closed {
		ps.pending = data
		ps.dirty = true
	}
	ps.mu.Unlock()
	if closed {
		return writePlanBytes(ps.planPath, data)
	}
	select {
	case ps.notifyCh <- struct{}{}:
	default:
	}
	return nil
}

// Flush immediately writes the latest snapshot (plus p if non-nil) to disk.
func (ps *PlanSaver) Flush(p *Plan) error {
	if p != nil {
		data, err := marshalPlanJSON(p)
		if err != nil {
			return err
		}
		ps.mu.Lock()
		closed := ps.closed
		if !closed {
			ps.pending = data
			ps.dirty = true
		}
		ps.mu.Unlock()
		if closed {
			return writePlanBytes(ps.planPath, data)
		}
	} else {
		ps.mu.Lock()
		closed := ps.closed
		ps.mu.Unlock()
		if closed {
			return nil
		}
	}

	ack := make(chan error, 1)
	select {
	case ps.flushReqCh <- ack:
		return <-ack
	case <-ps.doneCh:
		return ps.writePending()
	}
}

// Close flushes any pending snapshot and stops the background writer.
func (ps *PlanSaver) Close(p *Plan) error {
	var flushErr error
	if p != nil {
		flushErr = ps.Flush(p)
	}
	ps.closeOnce.Do(func() {
		ps.mu.Lock()
		ps.closed = true
		ps.mu.Unlock()
		close(ps.stopCh)
	})
	<-ps.doneCh
	return flushErr
}

// ValidatePlanSchema strictly validates a PLAN.json file against expected fields and ranges.
func ValidatePlanSchema(planPath string) error {
	data, err := os.ReadFile(planPath)
	if err != nil {
		return fmt.Errorf("read %q: %w", planPath, err)
	}
	var strict Plan
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&strict); err != nil {
		return fmt.Errorf("json schema mismatch: %w", err)
	}
	return ValidatePlan(&strict)
}

// ValidatePlan validates an in-memory Plan against required fields and value ranges.
func ValidatePlan(strict *Plan) error {
	if strict == nil {
		return errors.New("plan is nil")
	}
	if strings.TrimSpace(strict.FeatureBranch) == "" {
		return errors.New("missing required field: feature_branch")
	}
	if len(strict.Tasks) == 0 {
		return errors.New("tasks must contain at least 1 task")
	}
	for i, t := range strict.Tasks {
		label := t.ID
		if strings.TrimSpace(label) == "" {
			label = fmt.Sprintf("tasks[%d]", i)
		}
		if t.Wave < 1 {
			return fmt.Errorf("%s: wave must be >= 1", label)
		}
		if t.Attempts < 0 || t.Attempts > MaxAttempts {
			return fmt.Errorf("%s: attempts %d out of range [0,%d]", label, t.Attempts, MaxAttempts)
		}
		switch t.Status {
		case StatusTodo, StatusInProgress, StatusDone, StatusBlocked:
		default:
			return fmt.Errorf("%s: invalid status %q", label, t.Status)
		}
		switch strings.TrimSpace(t.Thinking) {
		case "", "low", "medium", "high":
		default:
			return fmt.Errorf("%s: invalid thinking %q", label, t.Thinking)
		}
		if _, err := ResolveTaskTimeout(t.Timeout, 6*time.Minute); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
	}
	return nil
}

// ValidateBranchName checks branch naming conventions and forbidden terms.
func ValidateBranchName(branch string) error {
	if !branchNameRegex.MatchString(branch) {
		return fmt.Errorf("%q must match ^(feat|fix|refactor|docs|test|chore)/[a-z0-9-]+$", branch)
	}
	if m := forbiddenTermRegex.FindString(branch); m != "" {
		return fmt.Errorf("%q contains forbidden term %q", branch, m)
	}
	return nil
}

// ValidateCommitMessage checks that msg is non-empty and free of forbidden terms.
func ValidateCommitMessage(msg string) error {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return errors.New("commit message must not be empty")
	}
	if m := forbiddenTermRegex.FindString(trimmed); m != "" {
		return fmt.Errorf("commit message %q contains forbidden term %q", trimmed, m)
	}
	return nil
}

// PathsOverlap reports whether two normalized allowlist entries overlap.
func PathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	if strings.HasSuffix(a, "/") && strings.HasPrefix(b, a) {
		return true
	}
	if strings.HasSuffix(b, "/") && strings.HasPrefix(a, b) {
		return true
	}
	return false
}

// OverlapsAnyTask reports whether candidate's writable_files overlap any task in others.
func OverlapsAnyTask(candidate Task, others []Task) bool {
	for _, other := range others {
		for _, a := range candidate.WritableFiles {
			for _, b := range other.WritableFiles {
				if PathsOverlap(a, b) {
					return true
				}
			}
		}
	}
	return false
}

// AssertDisjointWritableFiles verifies no two tasks in tasks share overlapping writable_files.
func AssertDisjointWritableFiles(tasks []Task) error {
	type owner struct {
		taskID string
		entry  string
	}
	seen := make([]owner, 0)
	for _, t := range tasks {
		for _, raw := range t.WritableFiles {
			norm := vcs.NormalizeAllowlistEntry(raw)
			for _, prev := range seen {
				if prev.taskID == t.ID {
					continue
				}
				if PathsOverlap(norm, prev.entry) {
					return fmt.Errorf("writable_files overlap between %s (%q) and %s (%q)",
						prev.taskID, prev.entry, t.ID, norm)
				}
			}
			seen = append(seen, owner{taskID: t.ID, entry: norm})
		}
	}
	return nil
}

// AssertDAGSiblingDisjointWritableFiles checks that non-ancestor/descendant tasks do not overlap writable_files.
func AssertDAGSiblingDisjointWritableFiles(tasks []Task) error {
	idxByID := make(map[string]int, len(tasks))
	for i, t := range tasks {
		idxByID[t.ID] = i
	}
	n := len(tasks)
	anc := make([][]bool, n)
	for i := range anc {
		anc[i] = make([]bool, n)
	}
	for i, t := range tasks {
		var stack []string
		stack = append(stack, t.DependsOn...)
		visited := make(map[string]bool)
		for len(stack) > 0 {
			dep := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if visited[dep] {
				continue
			}
			visited[dep] = true
			if depIdx, ok := idxByID[dep]; ok {
				anc[depIdx][i] = true
				stack = append(stack, tasks[depIdx].DependsOn...)
			}
		}
	}

	for i := 0; i < n; i++ {
		if tasks[i].Status == StatusDone {
			continue
		}
		for j := i + 1; j < n; j++ {
			if tasks[j].Status == StatusDone {
				continue
			}
			if anc[i][j] || anc[j][i] {
				continue
			}
			if err := AssertDisjointWritableFiles([]Task{tasks[i], tasks[j]}); err != nil {
				return fmt.Errorf("parallel DAG %v without dependency ordering", err)
			}
		}
	}
	return nil
}

// SelectWaves groups pending tasks (or targetID) by wave number.
func SelectWaves(tasks []Task, targetID string) (WavePlan, error) {
	wp := WavePlan{ByWave: make(map[int][]int)}
	foundTarget := false
	for i, t := range tasks {
		if targetID != "" {
			if t.ID != targetID {
				continue
			}
			foundTarget = true
		} else if t.Status == StatusDone {
			continue
		}
		if _, exists := wp.ByWave[t.Wave]; !exists {
			wp.Order = append(wp.Order, t.Wave)
		}
		wp.ByWave[t.Wave] = append(wp.ByWave[t.Wave], i)
	}
	if targetID != "" && !foundTarget {
		return wp, fmt.Errorf("task %q not found in plan", targetID)
	}
	sort.Ints(wp.Order)
	return wp, nil
}

// AllTasksDone reports whether every task in tasks has StatusDone.
func AllTasksDone(tasks []Task) bool {
	if len(tasks) == 0 {
		return false
	}
	for _, t := range tasks {
		if t.Status != StatusDone {
			return false
		}
	}
	return true
}

// IsWaveComplete reports whether every task in waveNum has StatusDone.
func IsWaveComplete(tasks []Task, waveNum int) bool {
	for _, t := range tasks {
		if t.Wave == waveNum && t.Status != StatusDone {
			return false
		}
	}
	return true
}

// ResetInProgressTasks resets IN_PROGRESS tasks back to TODO and saves planPath.
func ResetInProgressTasks(planPath string, p *Plan, planMu *sync.Mutex) {
	ResetInProgressTasksWithSaver(planPath, p, planMu, nil)
}

// ResetInProgressTasksWithSaver resets IN_PROGRESS tasks back to TODO and coordinates persistence with saver.
func ResetInProgressTasksWithSaver(planPath string, p *Plan, planMu *sync.Mutex, saver *PlanSaver) {
	planMu.Lock()
	defer planMu.Unlock()
	changed := false
	for i := range p.Tasks {
		if p.Tasks[i].Status == StatusInProgress {
			p.Tasks[i].Status = StatusTodo
			changed = true
		}
	}
	if !changed {
		return
	}
	if saver != nil {
		_ = saver.Close(p)
		return
	}
	_ = SavePlan(planPath, p)
}

// ResolveTaskTimeout parses taskTimeout or falls back to defaultTimeout (6m if <= 0).
func ResolveTaskTimeout(taskTimeout string, defaultTimeout time.Duration) (time.Duration, error) {
	trimmed := strings.TrimSpace(taskTimeout)
	if trimmed == "" {
		if defaultTimeout <= 0 {
			return 6 * time.Minute, nil
		}
		return defaultTimeout, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("invalid timeout %q: %w", trimmed, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("timeout %q must be > 0", trimmed)
	}
	return d, nil
}

// ResolveThinking escalates thinking budget by attempt number.
func ResolveThinking(base string, attempt int) string {
	b := strings.ToLower(strings.TrimSpace(base))
	if b == "" {
		b = "low"
	}
	if attempt >= 3 {
		return "high"
	}
	if attempt >= 2 && b == "low" {
		return "medium"
	}
	return b
}

// ResolveModel selects the model for attempt without repeated-error escalation.
func ResolveModel(planModel, escalationModel, taskModel string, attempt int) string {
	return ResolveModelForAttempt(planModel, escalationModel, taskModel, attempt, false)
}

// ResolveModelForAttempt selects the model for attempt, escalating on attempt >= 3 or repeated errors.
func ResolveModelForAttempt(planModel, escalationModel, taskModel string, attempt int, repeatedErr bool) string {
	if (attempt >= 3 || (attempt >= 2 && repeatedErr)) && strings.TrimSpace(escalationModel) != "" {
		return strings.TrimSpace(escalationModel)
	}
	if strings.TrimSpace(taskModel) != "" {
		return strings.TrimSpace(taskModel)
	}
	return strings.TrimSpace(planModel)
}

// ResolveRunnerAndModelForAttempt selects the effective runner and model for a given attempt,
// supporting task/plan escalation_chain, fallback_runner/fallback_model, and legacy escalation_model.
func ResolveRunnerAndModelForAttempt(p *Plan, t Task, defaultRunner string, attempt int, repeatedErr bool) (string, string) {
	baseRunner := ResolveTaskRunner(t, p, defaultRunner)
	planModel := ""
	planEscalationModel := ""
	planFallbackRunner := ""
	planFallbackModel := ""
	var planChain []EscalationTarget
	if p != nil {
		planModel = p.Model
		planEscalationModel = p.EscalationModel
		planFallbackRunner = p.FallbackRunner
		planFallbackModel = p.FallbackModel
		planChain = p.EscalationChain
	}
	baseModel := strings.TrimSpace(t.Model)
	if baseModel == "" {
		baseModel = strings.TrimSpace(planModel)
	}
	if attempt < 2 {
		return baseRunner, baseModel
	}

	var chain []EscalationTarget
	switch {
	case len(t.EscalationChain) > 0:
		chain = t.EscalationChain
	case strings.TrimSpace(t.FallbackRunner) != "" || strings.TrimSpace(t.FallbackModel) != "":
		chain = []EscalationTarget{{Runner: t.FallbackRunner, Model: t.FallbackModel}}
	case len(planChain) > 0:
		chain = planChain
	case strings.TrimSpace(planFallbackRunner) != "" || strings.TrimSpace(planFallbackModel) != "":
		chain = []EscalationTarget{{Runner: planFallbackRunner, Model: planFallbackModel}}
	default:
		return baseRunner, ResolveModelForAttempt(planModel, planEscalationModel, t.Model, attempt, repeatedErr)
	}

	idx := attempt - 2
	if idx >= len(chain) {
		idx = len(chain) - 1
	}
	target := chain[idx]
	runner := strings.TrimSpace(target.Runner)
	if runner == "" {
		runner = baseRunner
	}
	model := strings.TrimSpace(target.Model)
	if model == "" {
		model = baseModel
	}
	return runner, model
}

// NeedsNodeModules reports whether a task likely requires node_modules symlinked in its worktree.
func NeedsNodeModules(t Task) bool {
	if t.NeedsNodeModules {
		return true
	}
	for _, f := range t.WritableFiles {
		norm := vcs.NormalizeRelPath(f)
		if norm == "web" || strings.HasPrefix(norm, "web/") {
			return true
		}
	}
	for _, c := range t.TargetedChecks {
		lc := strings.ToLower(c)
		if strings.Contains(lc, "pnpm ") || strings.Contains(lc, "npm ") || strings.Contains(lc, "playwright") {
			return true
		}
	}
	return false
}

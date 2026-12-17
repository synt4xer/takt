package plan

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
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

// LoadPlanForRepo reads a plan file (.json/.jsonc or .yaml/.yml) and applies .agents/orchestrator.json and built-in defaults.
func LoadPlanForRepo(repoRoot, planPath string) (*Plan, error) {
	data, err := os.ReadFile(planPath)
	if err != nil {
		return nil, fmt.Errorf("read plan %q: %w", planPath, err)
	}
	var p Plan
	switch ext := strings.ToLower(filepath.Ext(planPath)); ext {
	case ".yaml", ".yml":
		yamlPlan, err := parsePlanYAML(data)
		if err != nil {
			return nil, fmt.Errorf("parse plan %q: %w", planPath, err)
		}
		p = *yamlPlan
	default:
		normalized, err := normalizeJSONC(data)
		if err != nil {
			return nil, fmt.Errorf("parse plan %q: %w", planPath, err)
		}
		if err := json.Unmarshal(normalized, &p); err != nil {
			return nil, fmt.Errorf("parse plan %q: %w", planPath, err)
		}
	}
	rc, err := LoadRepoConfig(repoRoot)
	if err != nil {
		return nil, err
	}
	ApplyRepoConfigDefaults(&p, rc)
	if strings.TrimSpace(p.Model) == "" {
		p.Model = DefaultModel
	}
	if len(p.ExcludeRules) == 0 && len(DefaultExcludeRules) > 0 {
		p.ExcludeRules = append([]string(nil), DefaultExcludeRules...)
	}
	if len(p.ForceInlineRules) == 0 && len(DefaultForceInlineRules) > 0 {
		p.ForceInlineRules = append([]string(nil), DefaultForceInlineRules...)
	}
	ApplyPlanDefaults(&p)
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

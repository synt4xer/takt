package scheduler

import (
	"context"
	"fmt"
	"os"
	"sort"
	"sync"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
)

const minPrewarmDependencyRatio = 0.5

type prewarmResult struct {
	dir string
	err error
}

type prewarmEntry struct {
	ch chan prewarmResult
}

type prewarmCandidate struct {
	index     int
	task      plan.Task
	ready     bool
	doneRatio float64
	critDepth int
	fanOut    int
}

type worktreePrewarmer struct {
	ctx      context.Context
	repoRoot string
	p        *plan.Plan
	cfg      RunConfig
	wtMu     *sync.Mutex

	mu      sync.Mutex
	entries map[string]*prewarmEntry
}

func newWorktreePrewarmer(repoRoot string, p *plan.Plan, cfg RunConfig, wtMu *sync.Mutex) *worktreePrewarmer {
	return &worktreePrewarmer{
		repoRoot: repoRoot,
		p:        p,
		cfg:      cfg,
		wtMu:     wtMu,
		entries:  make(map[string]*prewarmEntry),
	}
}

func (w *worktreePrewarmer) worktreeOptions(snap plan.Task) vcs.WorktreeOptions {
	copies := make([]string, 0, len(w.p.WorktreeCopies)+len(snap.WorktreeCopies))
	copies = append(copies, w.p.WorktreeCopies...)
	copies = append(copies, snap.WorktreeCopies...)
	return vcs.WorktreeOptions{
		Context:          w.ctx,
		TaskID:           snap.ID,
		TaskStatus:       snap.Status,
		NeedsNodeModules: plan.NeedsNodeModules(snap),
		WorktreeCopies:   copies,
		SetupCmd:         w.p.WorktreeSetupCmd,
		SkipWorker:       w.cfg.SkipWorker,
		Sandbox:          w.cfg.Sandbox,
		ExcludeRules:     w.p.ExcludeRules,
		ForceInlineRules: w.p.ForceInlineRules,
		GitLock:          w.wtMu,
	}
}

func (w *worktreePrewarmer) withWtLock(fn func()) {
	if w.wtMu != nil {
		w.wtMu.Lock()
		defer w.wtMu.Unlock()
	}
	fn()
}

func taskDependencyReadiness(t plan.Task, statusByID map[string]string) (bool, float64) {
	if len(t.DependsOn) == 0 {
		return true, 1
	}
	done := 0
	for _, dep := range t.DependsOn {
		if statusByID[dep] == plan.StatusDone {
			done++
		}
	}
	ratio := float64(done) / float64(len(t.DependsOn))
	return done == len(t.DependsOn), ratio
}

func selectPrewarmCandidates(tasks []plan.Task, running map[int]bool, existing map[string]bool, limit int) []prewarmCandidate {
	if limit <= 0 {
		return nil
	}
	statusByID := make(map[string]string, len(tasks))
	for _, t := range tasks {
		statusByID[t.ID] = t.Status
	}
	critDepth, fanOut := ComputeDAGPriorityScores(tasks)

	candidates := make([]prewarmCandidate, 0, len(tasks))
	for i, t := range tasks {
		if running[i] || t.Status != plan.StatusTodo {
			continue
		}
		if existing[t.ID] {
			continue
		}
		ready, ratio := taskDependencyReadiness(t, statusByID)
		if !ready && ratio < minPrewarmDependencyRatio {
			continue
		}
		candidates = append(candidates, prewarmCandidate{
			index:     i,
			task:      t,
			ready:     ready,
			doneRatio: ratio,
			critDepth: critDepth[t.ID],
			fanOut:    fanOut[t.ID],
		})
	}

	sort.Slice(candidates, func(a, b int) bool {
		ca, cb := candidates[a], candidates[b]
		if ca.ready != cb.ready {
			return ca.ready
		}
		if ca.doneRatio != cb.doneRatio {
			return ca.doneRatio > cb.doneRatio
		}
		if ca.critDepth != cb.critDepth {
			return ca.critDepth > cb.critDepth
		}
		if ca.fanOut != cb.fanOut {
			return ca.fanOut > cb.fanOut
		}
		if ca.task.Wave != cb.task.Wave {
			return ca.task.Wave < cb.task.Wave
		}
		if ca.task.ID != cb.task.ID {
			return ca.task.ID < cb.task.ID
		}
		return ca.index < cb.index
	})

	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	return candidates
}

// PrewarmCandidates speculatively prepares worktrees for up to limit upcoming TODO tasks
// that are immediately ready or have at least half of their dependencies DONE.
func (w *worktreePrewarmer) PrewarmCandidates(tasks []plan.Task, running map[int]bool, limit int) {
	if w.cfg.SkipWorker || limit <= 0 {
		return
	}

	type launch struct {
		task  plan.Task
		entry *prewarmEntry
	}

	w.mu.Lock()
	existing := make(map[string]bool, len(w.entries))
	for id := range w.entries {
		existing[id] = true
	}
	remaining := limit - len(w.entries)
	candidates := selectPrewarmCandidates(tasks, running, existing, remaining)
	launches := make([]launch, 0, len(candidates))
	for _, c := range candidates {
		if len(w.entries) >= limit {
			break
		}
		if _, exists := w.entries[c.task.ID]; exists {
			continue
		}
		entry := &prewarmEntry{ch: make(chan prewarmResult, 1)}
		w.entries[c.task.ID] = entry
		launches = append(launches, launch{task: c.task, entry: entry})
	}
	w.mu.Unlock()

	for _, l := range launches {
		go func(task plan.Task, e *prewarmEntry) {
			dir, err := vcs.PrepareWorktree(w.repoRoot, w.worktreeOptions(task))
			e.ch <- prewarmResult{dir: dir, err: err}
		}(l.task, l.entry)
	}
}

// TakeOrPrepare returns a pre-warmed worktree (auto-rebased onto current HEAD) or prepares one on demand.
func (w *worktreePrewarmer) TakeOrPrepare(snap plan.Task) (string, error) {
	w.mu.Lock()
	entry, ok := w.entries[snap.ID]
	if ok {
		delete(w.entries, snap.ID)
	}
	w.mu.Unlock()

	if ok {
		res := <-entry.ch
		if res.err == nil && res.dir != "" {
			w.withWtLock(func() {
				vcs.AutoRebaseWorktreeIfStale(w.repoRoot, res.dir)
			})
			return res.dir, nil
		}
	}
	return vcs.PrepareWorktree(w.repoRoot, w.worktreeOptions(snap))
}

// CleanupUnused removes any pre-warmed worktrees that were never claimed.
func (w *worktreePrewarmer) CleanupUnused(cleanWg *sync.WaitGroup) {
	w.mu.Lock()
	leftover := make(map[string]*prewarmEntry, len(w.entries))
	for id, e := range w.entries {
		leftover[id] = e
		delete(w.entries, id)
	}
	w.mu.Unlock()

	for id, entry := range leftover {
		cleanWg.Add(1)
		go func(taskID string, e *prewarmEntry) {
			defer cleanWg.Done()
			res := <-e.ch
			if res.err == nil && res.dir != "" {
				err := vcs.CleanWorktreeWithLock(w.repoRoot, taskID, w.wtMu, nil)
				if err != nil {
					fmt.Fprintf(os.Stderr, "[%s] warning: prewarmed worktree cleanup: %v\n", taskID, err)
				}
			}
		}(id, entry)
	}
}

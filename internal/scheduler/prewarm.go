package scheduler

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/synt4xer/takt/internal/plan"
	"github.com/synt4xer/takt/internal/vcs"
)

type prewarmResult struct {
	dir string
	err error
}

type prewarmEntry struct {
	ch chan prewarmResult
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

// PrewarmCandidates speculatively prepares worktrees for up to limit upcoming TODO tasks.
func (w *worktreePrewarmer) PrewarmCandidates(tasks []plan.Task, running map[int]bool, limit int) {
	if w.cfg.SkipWorker || limit <= 0 {
		return
	}
	w.mu.Lock()
	active := len(w.entries)
	var toLaunch []plan.Task
	for i, t := range tasks {
		if active+len(toLaunch) >= limit {
			break
		}
		if running[i] || t.Status != plan.StatusTodo {
			continue
		}
		if _, exists := w.entries[t.ID]; exists {
			continue
		}
		entry := &prewarmEntry{ch: make(chan prewarmResult, 1)}
		w.entries[t.ID] = entry
		toLaunch = append(toLaunch, t)
	}
	w.mu.Unlock()

	for _, snap := range toLaunch {
		w.mu.Lock()
		entry := w.entries[snap.ID]
		w.mu.Unlock()
		go func(task plan.Task, e *prewarmEntry) {
			dir, err := vcs.PrepareWorktree(w.repoRoot, w.worktreeOptions(task))
			e.ch <- prewarmResult{dir: dir, err: err}
		}(snap, entry)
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
			vcs.AutoRebaseWorktreeIfStale(w.repoRoot, res.dir)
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
				w.wtMu.Lock()
				err := vcs.CleanWorktree(w.repoRoot, taskID, nil)
				w.wtMu.Unlock()
				if err != nil {
					fmt.Fprintf(os.Stderr, "[%s] warning: prewarmed worktree cleanup: %v\n", taskID, err)
				}
			}
		}(id, entry)
	}
}

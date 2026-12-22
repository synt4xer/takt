package mcp

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
)

const maxStderrBytes = 64 * 1024

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.max > 0 && b.buf.Len()+len(p) > b.max {
		if len(p) >= b.max {
			b.buf.Reset()
			b.buf.Write(p[len(p)-b.max:])
			return n, nil
		}
		drop := b.buf.Len() + len(p) - b.max
		b.buf.Next(drop)
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Session tracks a subprocess takt invocation started by MCP.
type Session struct {
	RunID     string    `json:"run_id"`
	TaskID    string    `json:"task_id,omitempty"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`

	mu       sync.Mutex
	done     chan struct{}
	exitCode int
	err      error
	stderr   syncBuffer
}

// Done returns a channel closed when the subprocess exits.
func (s *Session) Done() <-chan struct{} { return s.done }

// ExitInfo returns finished flag, exit code, stderr tail, and error.
func (s *Session) ExitInfo() (finished bool, code int, stderr string, err error) {
	select {
	case <-s.done:
		s.mu.Lock()
		code, err = s.exitCode, s.err
		s.mu.Unlock()
		return true, code, s.stderr.String(), err
	default:
		return false, 0, s.stderr.String(), nil
	}
}

// SessionManager spawns and tracks takt subprocesses for one repository root.
type SessionManager struct {
	exePath  string
	repoRoot string

	mu       sync.Mutex
	sessions map[string][]*Session
	latest   string
}

// NewSessionManager creates a manager executing exePath inside repoRoot.
func NewSessionManager(exePath, repoRoot string) *SessionManager {
	if exePath == "" {
		if self, err := os.Executable(); err == nil {
			exePath = self
		}
	}
	return &SessionManager{
		exePath:  exePath,
		repoRoot: repoRoot,
		sessions: make(map[string][]*Session),
	}
}

// Start spawns exePath with args in repoRoot and returns the tracked Session.
func (m *SessionManager) Start(ctx context.Context, runID, taskID string, args []string) (*Session, error) {
	cmd := exec.CommandContext(ctx, m.exePath, args...)
	cmd.Dir = m.repoRoot

	sess := &Session{
		RunID:     runID,
		TaskID:    taskID,
		StartedAt: time.Now().UTC(),
		done:      make(chan struct{}),
		stderr:    syncBuffer{max: maxStderrBytes},
	}
	cmd.Stderr = &sess.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start takt subprocess: %w", err)
	}
	sess.PID = cmd.Process.Pid

	m.mu.Lock()
	m.sessions[runID] = append(m.sessions[runID], sess)
	m.latest = runID
	m.mu.Unlock()

	go func() {
		defer close(sess.done)
		err := cmd.Wait()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = 1
			}
		}
		sess.mu.Lock()
		sess.exitCode = code
		sess.err = err
		sess.mu.Unlock()
	}()
	return sess, nil
}

// Get returns the most recently started Session for runID if tracked by this server.
func (m *SessionManager) Get(runID string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.sessions[runID]
	if len(list) == 0 {
		return nil, false
	}
	return list[len(list)-1], true
}

// All returns all Sessions started for runID in start order.
func (m *SessionManager) All(runID string) []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.sessions[runID]
	if len(list) == 0 {
		return nil
	}
	out := make([]*Session, len(list))
	copy(out, list)
	return out
}

// LatestRunID returns the most recently started run ID tracked by this server.
func (m *SessionManager) LatestRunID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.latest
}

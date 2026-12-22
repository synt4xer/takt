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
	stderr   bytes.Buffer
}

// Done returns a channel closed when the subprocess exits.
func (s *Session) Done() <-chan struct{} { return s.done }

// ExitInfo returns finished flag, exit code, stderr tail, and error.
func (s *Session) ExitInfo() (finished bool, code int, stderr string, err error) {
	select {
	case <-s.done:
		s.mu.Lock()
		defer s.mu.Unlock()
		return true, s.exitCode, s.stderr.String(), s.err
	default:
		s.mu.Lock()
		defer s.mu.Unlock()
		return false, 0, s.stderr.String(), nil
	}
}

// SessionManager spawns and tracks takt subprocesses for one repository root.
type SessionManager struct {
	exePath  string
	repoRoot string

	mu       sync.Mutex
	sessions map[string]*Session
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
		sessions: make(map[string]*Session),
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
	}
	cmd.Stderr = &sess.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start takt subprocess: %w", err)
	}
	sess.PID = cmd.Process.Pid

	m.mu.Lock()
	m.sessions[runID] = sess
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

// Get returns the Session for runID if started by this server.
func (m *SessionManager) Get(runID string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[runID]
	return s, ok
}

// LatestRunID returns the most recently started run ID tracked by this server.
func (m *SessionManager) LatestRunID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.latest
}

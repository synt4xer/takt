package telemetry

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"time"
)

var validRunIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidateRunID rejects run IDs that could escape .agents/runs.
func ValidateRunID(runID string) error {
	if !validRunIDPattern.MatchString(runID) {
		return fmt.Errorf("invalid run ID %q: must match %s", runID, validRunIDPattern.String())
	}
	return nil
}

// NewRunID generates a sortable, collision-resistant run ID using UTC time and 4 random bytes.
func NewRunID(now time.Time) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return now.UTC().Format("20060102T150405.000000000Z")
	}
	return fmt.Sprintf("%s-%s", now.UTC().Format("20060102T150405Z"), hex.EncodeToString(b[:]))
}

// RunDir returns .agents/runs/<runID> under repoRoot.
func RunDir(repoRoot, runID string) string {
	return filepath.Join(repoRoot, ".agents", "runs", runID)
}

// RunEventsPath returns .agents/runs/<runID>/events.jsonl under repoRoot.
func RunEventsPath(repoRoot, runID string) string {
	return filepath.Join(RunDir(repoRoot, runID), "events.jsonl")
}

// RunTaskStateDir returns .agents/runs/<runID>/tasks under repoRoot.
func RunTaskStateDir(repoRoot, runID string) string {
	return filepath.Join(RunDir(repoRoot, runID), "tasks")
}

// RunTaskStatePath returns .agents/runs/<runID>/tasks/<taskID>.json under repoRoot.
func RunTaskStatePath(repoRoot, runID, taskID string) string {
	return filepath.Join(RunTaskStateDir(repoRoot, runID), taskID+".json")
}

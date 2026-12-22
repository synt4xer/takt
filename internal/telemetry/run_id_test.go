package telemetry

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewRunIDAndValidate(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	seen := make(map[string]bool)
	for range 32 {
		id := NewRunID(now)
		if err := ValidateRunID(id); err != nil {
			t.Fatalf("NewRunID generated invalid ID %q: %v", id, err)
		}
		if !strings.HasPrefix(id, "20261222T100000Z-") {
			t.Fatalf("unexpected prefix in %q", id)
		}
		if seen[id] {
			t.Fatalf("collision detected for %q", id)
		}
		seen[id] = true
	}

	for _, bad := range []string{"", "..", "../x", "a/b", "bad id", "-dash"} {
		if err := ValidateRunID(bad); err == nil {
			t.Errorf("ValidateRunID(%q) expected error, got nil", bad)
		}
	}
}

func TestRunPaths(t *testing.T) {
	root := "/repo"
	if got := RunDir(root, "r1"); got != filepath.Join(root, ".agents", "runs", "r1") {
		t.Fatalf("RunDir = %q", got)
	}
	if got := RunEventsPath(root, "r1"); got != filepath.Join(root, ".agents", "runs", "r1", "events.jsonl") {
		t.Fatalf("RunEventsPath = %q", got)
	}
	if got := RunTaskStatePath(root, "r1", "T1"); got != filepath.Join(root, ".agents", "runs", "r1", "tasks", "T1.json") {
		t.Fatalf("RunTaskStatePath = %q", got)
	}
}

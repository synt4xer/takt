package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolLoopDetector_ObserveToolResult(t *testing.T) {
	d := &ToolLoopDetector{}
	if err := d.ObserveToolResult("bash", "go test", true); err != nil {
		t.Fatalf("unexpected err 1: %v", err)
	}
	if err := d.ObserveToolResult("bash", "go test", false); err != nil {
		t.Fatalf("unexpected err on reset: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := d.ObserveToolResult("read", "foo.go", true); err != nil {
			t.Fatalf("unexpected err before threshold: %v", err)
		}
	}
	if err := d.ObserveToolResult("read", "foo.go", true); err == nil || !strings.Contains(err.Error(), "loop detected") {
		t.Fatalf("expected loop detected on 3rd identical failure, got %v", err)
	}
}

func TestExtractNeedFileRequest_TableDriven(t *testing.T) {
	cases := []struct {
		name string
		line string
		want string
	}{
		{"empty", "   ", ""},
		{"plain text", "NEED_FILE: internal/plan/plan.go", "NEED_FILE: internal/plan/plan.go"},
		{"invalid json", "{bad", ""},
		{"jsonl blocks", `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"NEED_FILE: a.go"}]}}`, "NEED_FILE: a.go"},
		{"jsonl plain string", `{"type":"message_end","message":{"role":"assistant","content":"NEED_FILE: b.go"}}`, "NEED_FILE: b.go"},
		{"non-assistant ignored", `{"type":"message_end","message":{"role":"user","content":"NEED_FILE: c.go"}}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractNeedFileRequest([]byte(tc.line)); got != tc.want {
				t.Errorf("ExtractNeedFileRequest = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClassifyFailureReason_TableDriven(t *testing.T) {
	cases := []struct {
		err  string
		want string
	}{
		{"", ""},
		{"context deadline exceeded", "timeout"},
		{"out-of-scope file modified", "out-of-scope"},
		{"loop detected: 3 consecutive", "loop"},
		{"undefined: FooBar", "compile"},
		{"targeted_check failed", "test"},
		{"unexpected gate rejection", "gate"},
	}
	for _, tc := range cases {
		if got := ClassifyFailureReason(tc.err); got != tc.want {
			t.Errorf("ClassifyFailureReason(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestSummarizeToolArgs_TableDriven(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "", ""},
		{"invalid json", "{", ""},
		{"command", `{"command":"go test ./..."}`, "go test ./..."},
		{"path", `{"path":"cmd/main.go"}`, "cmd/main.go"},
		{"paths slice", `{"paths":["a.go","b.go"]}`, "a.go, b.go"},
		{"none matching", `{"other":123}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SummarizeToolArgs(json.RawMessage(tc.raw)); got != tc.want {
				t.Errorf("SummarizeToolArgs(%s) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestRotateLogIfNeeded_TableDriven(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "worker.log")

	if err := RotateLogIfNeeded(logPath, 0); err != nil {
		t.Fatalf("maxBytes<=0 should be nil: %v", err)
	}
	if err := RotateLogIfNeeded(logPath, 100); err != nil {
		t.Fatalf("missing file should be nil: %v", err)
	}
	if err := os.WriteFile(logPath, []byte("small"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RotateLogIfNeeded(logPath, 100); err != nil {
		t.Fatalf("small file should be nil: %v", err)
	}
	if err := os.WriteFile(logPath, []byte(strings.Repeat("x", 150)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RotateLogIfNeeded(logPath, 100); err != nil {
		t.Fatalf("rotate failed: %v", err)
	}
	if _, err := os.Stat(logPath + ".1"); err != nil {
		t.Fatalf("expected rotated file %s.1: %v", logPath, err)
	}
}

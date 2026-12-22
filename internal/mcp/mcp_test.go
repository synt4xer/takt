package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/synt4xer/takt/internal/telemetry"
	"github.com/synt4xer/takt/internal/ui"
)

func TestMCPInitializeToolsResourcesAndEvents(t *testing.T) {
	repo := t.TempDir()
	agentsDir := filepath.Join(repo, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "PLAN.json"), []byte(`{"feature_branch":"feat/mcp","tasks":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "status.json"), []byte(`{"feature_branch":"feat/mcp","tasks":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	em, err := ui.NewMultiEventEmitter("run-mcp", nil, ui.EventFormatText, telemetry.RunEventsPath(repo, "run-mcp"))
	if err != nil {
		t.Fatal(err)
	}
	em.Emit(ui.ProgressEvent{Type: ui.EventTaskStarted, TaskID: "T1", Wave: 1})
	em.Emit(ui.ProgressEvent{Type: ui.EventTaskFinished, TaskID: "T1", Status: "DONE"})
	_ = em.Close()

	srv := NewServer(repo, "takt", "test")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx, inR, outW)
		_ = outW.Close()
	}()

	send := func(line string) {
		t.Helper()
		if _, err := io.WriteString(inW, line+"\n"); err != nil {
			t.Fatalf("write request: %v", err)
		}
	}
	scanner := bufio.NewScanner(outR)
	recv := func() Response {
		t.Helper()
		if !scanner.Scan() {
			t.Fatalf("unexpected EOF reading response (err=%v)", scanner.Err())
		}
		var resp Response
		if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response %q: %v", scanner.Text(), err)
		}
		return resp
	}

	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	initResp := recv()
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}
	initMap, _ := initResp.Result.(map[string]any)
	if initMap["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocolVersion = %v, want 2025-03-26", initMap["protocolVersion"])
	}

	// Notification produces no response.
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)

	send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	toolsResp := recv()
	if toolsResp.Error != nil {
		t.Fatalf("tools/list error: %+v", toolsResp.Error)
	}
	toolsMap, _ := toolsResp.Result.(map[string]any)
	toolsSlice, _ := toolsMap["tools"].([]any)
	if len(toolsSlice) != 8 {
		t.Fatalf("tools/list count = %d, want 8", len(toolsSlice))
	}

	send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"takt_events","arguments":{"run_id":"run-mcp","after":1}}}`)
	evResp := recv()
	if evResp.Error != nil {
		t.Fatalf("takt_events error: %+v", evResp.Error)
	}
	evBytes, _ := json.Marshal(evResp.Result)
	if !strings.Contains(string(evBytes), "task_finished") || strings.Contains(string(evBytes), "task_started") {
		t.Fatalf("expected only task_finished after seq 1, got %s", string(evBytes))
	}

	send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"takt_control","arguments":{"action":"approve-scope","task_id":"T1","file":"../escape.go"}}}`)
	ctrlResp := recv()
	if ctrlResp.Error != nil {
		t.Fatalf("unexpected RPC error: %+v", ctrlResp.Error)
	}
	ctrlBytes, _ := json.Marshal(ctrlResp.Result)
	if !strings.Contains(string(ctrlBytes), `"isError":true`) {
		t.Fatalf("expected isError:true for path traversal, got %s", string(ctrlBytes))
	}

	send(`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"takt://plan"}}`)
	resResp := recv()
	if resResp.Error != nil {
		t.Fatalf("resources/read error: %+v", resResp.Error)
	}
	resBytes, _ := json.Marshal(resResp.Result)
	if !strings.Contains(string(resBytes), "feat/mcp") {
		t.Fatalf("expected plan content, got %s", string(resBytes))
	}

	send(`{"jsonrpc":"2.0","id":6,"method":"resources/read","params":{"uri":"takt://tasks/../bad/log"}}`)
	badRes := recv()
	if badRes.Error == nil {
		t.Fatalf("expected error for invalid task ID in resource URI")
	}

	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestConfigSnippets(t *testing.T) {
	for _, client := range []string{"antigravity", "claude", "codex", "cursor", "opencode", "generic"} {
		out, err := ConfigSnippet(client, "/usr/local/bin/takt", "/repo")
		if err != nil {
			t.Fatalf("ConfigSnippet(%s): %v", client, err)
		}
		if !strings.Contains(out, "/usr/local/bin/takt") || !strings.Contains(out, "--lock-repo") {
			t.Fatalf("ConfigSnippet(%s) missing binary or --lock-repo:\n%s", client, out)
		}
	}
	if _, err := ConfigSnippet("unknown", "takt", ""); err == nil {
		t.Fatal("expected error for unknown client")
	}
}

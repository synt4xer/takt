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
	"time"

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
	caps, _ := initMap["capabilities"].(map[string]any)
	resCaps, _ := caps["resources"].(map[string]any)
	if sub, ok := resCaps["subscribe"].(bool); ok && sub {
		t.Fatalf("capabilities.resources should not advertise subscribe:true, got %+v", resCaps)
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

	send(`{"jsonrpc":"2.0","id":7,"method":"resources/subscribe","params":{"uri":"takt://status"}}`)
	subRes := recv()
	if subRes.Error == nil || subRes.Error.Code != CodeMethodNotFound {
		t.Fatalf("expected CodeMethodNotFound for resources/subscribe, got %+v", subRes)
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

func TestMCPSessionManagerRaceAndMultipleSessionsPerRunID(t *testing.T) {
	repo := t.TempDir()
	script := filepath.Join(repo, "fake-takt.sh")
	body := "#!/bin/sh\necho err-line-1 >&2\nsleep 0.05\necho err-line-2 >&2\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := NewSessionManager(script, repo)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	s1, err := mgr.Start(ctx, "shared-run", "T1", nil)
	if err != nil {
		t.Fatalf("Start s1: %v", err)
	}
	s2, err := mgr.Start(ctx, "shared-run", "T2", nil)
	if err != nil {
		t.Fatalf("Start s2: %v", err)
	}

	// Poll ExitInfo while subprocesses write stderr concurrently.
	for {
		f1, _, _, _ := s1.ExitInfo()
		f2, _, _, _ := s2.ExitInfo()
		if f1 && f2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	all := mgr.All("shared-run")
	if len(all) != 2 {
		t.Fatalf("All(shared-run) len = %d, want 2", len(all))
	}
	latest, ok := mgr.Get("shared-run")
	if !ok || latest.TaskID != "T2" {
		t.Fatalf("Get(shared-run) = (%+v, %v), want T2", latest, ok)
	}
	_, code, stderr, err := s1.ExitInfo()
	if err != nil || code != 0 || !strings.Contains(stderr, "err-line-2") {
		t.Fatalf("s1 ExitInfo = (code=%d stderr=%q err=%v)", code, stderr, err)
	}
}

func TestMCPValidationControlRunAndConcurrentPing(t *testing.T) {
	repo := t.TempDir()
	script := filepath.Join(repo, "fake-takt.sh")
	body := "#!/bin/sh\nif [ \"$1\" = \"run\" ]; then\n  sleep 0.15\n  exit 0\nfi\necho \"ok $@\"\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(repo, script, "test")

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
	isToolError := func(resp Response) bool {
		b, _ := json.Marshal(resp.Result)
		return strings.Contains(string(b), `"isError":true`)
	}

	// Negative after cursor rejected.
	send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"takt_events","arguments":{"run_id":"r1","after":-1}}}`)
	if r := recv(); !isToolError(r) {
		t.Fatalf("expected isError for negative after in takt_events, got %+v", r)
	}
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"takt_wait","arguments":{"run_id":"r1","after":-5}}}`)
	if r := recv(); !isToolError(r) {
		t.Fatalf("expected isError for negative after in takt_wait, got %+v", r)
	}

	// Plan path traversal rejected.
	for id, tc := range []struct {
		name string
		args string
	}{
		{"takt_check", `{"plan":"../outside.json"}`},
		{"takt_inspect", `{"task_id":"T1","plan":"/etc/passwd"}`},
		{"takt_control", `{"action":"retry","task_id":"T1","plan":"../outside.json"}`},
		{"takt_start", `{"run_id":"r-bad","plan":"../outside.json"}`},
	} {
		send(`{"jsonrpc":"2.0","id":` + string(rune('3'+id)) + `,"method":"tools/call","params":{"name":"` + tc.name + `","arguments":` + tc.args + `}}`)
		if r := recv(); !isToolError(r) {
			t.Fatalf("expected isError for plan traversal in %s, got %+v", tc.name, r)
		}
	}

	// Control pause/resume.
	send(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"takt_control","arguments":{"action":"pause"}}}`)
	if r := recv(); r.Error != nil || isToolError(r) {
		t.Fatalf("pause failed: %+v", r)
	}
	send(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"takt_control","arguments":{"action":"resume"}}}`)
	if r := recv(); r.Error != nil || isToolError(r) {
		t.Fatalf("resume failed: %+v", r)
	}

	// Start background run and ensure ping returns before takt_wait completes.
	send(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"takt_start","arguments":{"run_id":"r-bg","task_id":"T1"}}}`)
	if r := recv(); r.Error != nil || isToolError(r) {
		t.Fatalf("takt_start failed: %+v", r)
	}
	send(`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"takt_wait","arguments":{"run_id":"r-bg","timeout_sec":5}}}`)
	send(`{"jsonrpc":"2.0","id":14,"method":"ping"}`)
	first := recv()
	second := recv()
	gotIDs := string(first.ID) + "," + string(second.ID)
	if !strings.Contains(gotIDs, "13") || !strings.Contains(gotIDs, "14") {
		t.Fatalf("expected responses for 13 and 14, got %s", gotIDs)
	}
	if string(first.ID) != "14" {
		t.Fatalf("expected ping (14) to finish before takt_wait (13), got first=%s", string(first.ID))
	}

	// Synchronous takt_run.
	send(`{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"takt_run","arguments":{"run_id":"r-sync","task_id":"T2"}}}`)
	if r := recv(); r.Error != nil || isToolError(r) {
		t.Fatalf("takt_run failed: %+v", r)
	}

	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestMCPWaitExternalActiveRun(t *testing.T) {
	repo := t.TempDir()
	tasksDir := filepath.Join(telemetry.RunDir(repo, "ext-active"), "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tasksDir, "T1.json"), []byte(`{"id":"T1","status":"IN_PROGRESS"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(repo, "takt", "test")
	res := srv.callTool(context.Background(), "takt_wait", json.RawMessage(`{"run_id":"ext-active","timeout_sec":1}`))
	if res.IsError || len(res.Content) == 0 {
		t.Fatalf("takt_wait failed: %+v", res)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].Text), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if finished, ok := payload["finished"].(bool); !ok || finished {
		t.Fatalf("expected finished=false for active external run, got %v (payload=%s)", payload["finished"], res.Content[0].Text)
	}
}

func TestMCPServeCancelsBackgroundSubprocessOnEOF(t *testing.T) {
	repo := t.TempDir()
	marker := filepath.Join(repo, "leaked")
	script := filepath.Join(repo, "fake-takt.sh")
	body := "#!/bin/sh\nsleep 1\necho leaked > \"" + marker + "\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(repo, script, "test")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background(), inR, outW)
		_ = outW.Close()
	}()

	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"takt_start","arguments":{"run_id":"r-eof","task_id":"T1"}}}`+"\n"); err != nil {
		t.Fatalf("write takt_start: %v", err)
	}
	scanner := bufio.NewScanner(outR)
	if !scanner.Scan() {
		t.Fatalf("expected takt_start response, err=%v", scanner.Err())
	}

	_ = inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit promptly after stdin EOF")
	}

	sess, ok := srv.sessions.Get("r-eof")
	if !ok {
		t.Fatal("expected session r-eof to be recorded")
	}
	select {
	case <-sess.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("background takt_start subprocess was not canceled on stdin EOF")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("background subprocess survived stdin EOF and wrote marker file")
	}
}

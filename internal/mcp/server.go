package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/synt4xer/takt/internal/ui"
	"github.com/synt4xer/takt/internal/vcs"
)

// Server implements a minimal stdlib JSON-RPC 2.0 MCP server over stdio.
type Server struct {
	repoRoot string
	version  string
	lockRepo bool
	sessions *SessionManager

	writeMu sync.Mutex
	subMu   sync.Mutex
	subs    map[string]bool
}

// SetLockRepo configures strict repository containment for plan paths.
func (s *Server) SetLockRepo(locked bool) {
	s.lockRepo = locked
}

// NewServer creates an MCP server bound to repoRoot using exePath for subprocesses.
func NewServer(repoRoot, exePath, version string) *Server {
	if version == "" {
		version = "dev"
	}
	return &Server{
		repoRoot: repoRoot,
		version:  version,
		sessions: NewSessionManager(exePath, repoRoot),
		subs:     make(map[string]bool),
	}
}

// Serve reads newline-delimited JSON-RPC 2.0 messages from in and writes responses to out.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var wg sync.WaitGroup
	defer wg.Wait()

	for scanner.Scan() {
		if ctx.Err() != nil {
			return nil
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			s.writeResponse(out, Response{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &RPCError{Code: CodeParseError, Message: fmt.Sprintf("parse error: %v", err)},
			})
			continue
		}
		if len(req.ID) == 0 {
			continue
		}
		if req.Method == "initialize" {
			s.writeResponse(out, s.handleRequest(ctx, req))
			continue
		}
		wg.Add(1)
		go func(r Request) {
			defer wg.Done()
			s.writeResponse(out, s.handleRequest(ctx, r))
		}(req)
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

func (s *Server) handleRequest(ctx context.Context, req Request) Response {
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		return Response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": NegotiateProtocolVersion(params.ProtocolVersion),
				"capabilities": map[string]any{
					"tools":     map[string]any{},
					"resources": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "takt",
					"version": s.version,
				},
			},
		}

	case "ping":
		return Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}

	case "tools/list":
		return Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": listTools()}}

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return Response{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &RPCError{Code: CodeInvalidParams, Message: err.Error()},
			}
		}
		res := s.callTool(ctx, params.Name, params.Arguments)
		return Response{JSONRPC: "2.0", ID: req.ID, Result: res}

	case "resources/list":
		return Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"resources": listResources()}}

	case "resources/read":
		var params struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.URI == "" {
			return Response{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &RPCError{Code: CodeInvalidParams, Message: "uri is required"},
			}
		}
		contents, err := s.readResource(params.URI)
		if err != nil {
			return Response{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &RPCError{Code: CodeInternalError, Message: err.Error()},
			}
		}
		return Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"contents": contents}}

	case "resources/subscribe":
		var params struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.URI == "" {
			return Response{JSONRPC: "2.0", ID: req.ID, Error: &RPCError{Code: CodeInvalidParams, Message: "uri is required"}}
		}
		s.subMu.Lock()
		s.subs[params.URI] = true
		s.subMu.Unlock()
		return Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}

	case "resources/unsubscribe":
		var params struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.URI == "" {
			return Response{JSONRPC: "2.0", ID: req.ID, Error: &RPCError{Code: CodeInvalidParams, Message: "uri is required"}}
		}
		s.subMu.Lock()
		delete(s.subs, params.URI)
		s.subMu.Unlock()
		return Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}

	default:
		return Response{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &RPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func (s *Server) writeResponse(out io.Writer, resp Response) {
	data, err := marshalCompact(resp)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = out.Write(append(data, '\n'))
}

func (s *Server) readStatusFile() (ui.LiveStatus, error) {
	data, err := os.ReadFile(filepath.Join(s.repoRoot, ".agents", "status.json"))
	if err != nil {
		return ui.LiveStatus{}, err
	}
	var live ui.LiveStatus
	if err := json.Unmarshal(data, &live); err != nil {
		return ui.LiveStatus{}, err
	}
	info := vcs.InspectOrchestratorLock(s.repoRoot)
	live.ProcessAlive = info.Held && info.Alive
	return live, nil
}

func marshalCompact(v any) ([]byte, error) {
	return json.Marshal(v)
}

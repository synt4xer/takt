package mcp

import (
	"encoding/json"
	"fmt"
)

// Supported MCP protocol versions ordered newest first.
var SupportedProtocolVersions = []string{
	"2025-03-26",
	"2024-11-05",
}

// Standard JSON-RPC 2.0 error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// Request represents an incoming JSON-RPC 2.0 request or notification.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response represents an outgoing JSON-RPC 2.0 response.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Notification represents an outgoing JSON-RPC 2.0 notification.
type Notification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// RPCError carries a JSON-RPC 2.0 error payload.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ToolDef describes an MCP tool returned by tools/list.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ToolResult is the MCP tools/call result payload.
type ToolResult struct {
	Content []ToolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// ToolContent represents a single content block in ToolResult.
type ToolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ResourceDef describes a static MCP resource returned by resources/list.
type ResourceDef struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// ResourceContent is one item inside resources/read result.contents.
type ResourceContent struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text"`
}

// NegotiateProtocolVersion picks the requested version if supported, otherwise the latest.
func NegotiateProtocolVersion(requested string) string {
	for _, v := range SupportedProtocolVersions {
		if v == requested {
			return v
		}
	}
	return SupportedProtocolVersions[0]
}

// JSONToolResult marshals v as indented JSON inside an MCP text content block.
func JSONToolResult(v any) ToolResult {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ErrorToolResult(fmt.Errorf("marshal result: %w", err))
	}
	return ToolResult{
		Content: []ToolContent{{Type: "text", Text: string(data)}},
	}
}

// ErrorToolResult wraps err in an MCP error tool result.
func ErrorToolResult(err error) ToolResult {
	return ToolResult{
		IsError: true,
		Content: []ToolContent{{Type: "text", Text: err.Error()}},
	}
}

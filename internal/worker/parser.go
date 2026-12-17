package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
)

// ParsedOutputEvent is the normalized representation of one JSONL line from any CLI runner.
type ParsedOutputEvent struct {
	Text      string
	ToolName  string
	FilePath  string
	Milestone string
	ModelErr  string
}

var (
	defaultTextPaths  = []string{"text", "content", "result", "delta", "message.content", "part.text", "data.text", "delta.text"}
	defaultToolPaths  = []string{"tool", "toolName", "tool_name", "name", "part.tool", "tool_use.name", "call.tool", "item.name"}
	defaultFilePaths  = []string{"file", "path", "file_path", "target_file", "input.file_path", "input.path", "args.path", "arguments.path"}
	defaultErrorPaths = []string{"error.message", "error", "err", "message.error"}
)

type compiledOutputParser struct {
	textPaths  [][]string
	toolPaths  [][]string
	filePaths  [][]string
	errorPaths [][]string
	usagePaths [][]string
}

func compileDotPaths(paths []string) [][]string {
	out := make([][]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, strings.Split(p, "."))
	}
	return out
}

func compileOutputParser(spec *OutputParserSpec) *compiledOutputParser {
	textPaths, toolPaths, filePaths, errorPaths := defaultTextPaths, defaultToolPaths, defaultFilePaths, defaultErrorPaths
	usagePath := "usage"
	if spec != nil {
		if len(spec.TextPaths) > 0 {
			textPaths = spec.TextPaths
		}
		if len(spec.ToolPaths) > 0 {
			toolPaths = spec.ToolPaths
		}
		if len(spec.FilePaths) > 0 {
			filePaths = spec.FilePaths
		}
		if len(spec.ErrorPaths) > 0 {
			errorPaths = spec.ErrorPaths
		}
		if strings.TrimSpace(spec.UsagePath) != "" {
			usagePath = strings.TrimSpace(spec.UsagePath)
		}
	}
	return &compiledOutputParser{
		textPaths:  compileDotPaths(textPaths),
		toolPaths:  compileDotPaths(toolPaths),
		filePaths:  compileDotPaths(filePaths),
		errorPaths: compileDotPaths(errorPaths),
		usagePaths: compileDotPaths([]string{usagePath, "message.usage", "stats.usage"}),
	}
}

var (
	defaultCompiledOutputParser = compileOutputParser(nil)
	compiledParserCache         sync.Map // map[*OutputParserSpec]*compiledOutputParser
	keepaliveEventTypes         = map[string]bool{
		"ping": true, "pong": true, "keepalive": true, "keep_alive": true, "heartbeat": true,
	}
)

func compiledOutputParserFor(spec *OutputParserSpec) *compiledOutputParser {
	if spec == nil {
		return defaultCompiledOutputParser
	}
	if cached, ok := compiledParserCache.Load(spec); ok {
		return cached.(*compiledOutputParser)
	}
	compiled := compileOutputParser(spec)
	actual, _ := compiledParserCache.LoadOrStore(spec, compiled)
	return actual.(*compiledOutputParser)
}

func isKeepaliveJSONLine(line []byte) bool {
	depth := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case '"':
			start := i + 1
			i++
			for i < len(line) {
				if line[i] == '\\' {
					i += 2
					continue
				}
				if line[i] == '"' {
					break
				}
				i++
			}
			if i >= len(line) {
				return false
			}
			if depth != 1 || string(line[start:i]) != "type" {
				continue
			}
			j := i + 1
			for j < len(line) && (line[j] == ' ' || line[j] == '\t' || line[j] == '\r' || line[j] == '\n') {
				j++
			}
			if j >= len(line) || line[j] != ':' {
				return false
			}
			j++
			for j < len(line) && (line[j] == ' ' || line[j] == '\t' || line[j] == '\r' || line[j] == '\n') {
				j++
			}
			if j >= len(line) || line[j] != '"' {
				return false
			}
			vstart := j + 1
			k := vstart
			for k < len(line) {
				if line[k] == '\\' {
					k += 2
					continue
				}
				if line[k] == '"' {
					break
				}
				k++
			}
			if k >= len(line) {
				return false
			}
			return keepaliveEventTypes[string(line[vstart:k])]
		}
	}
	return false
}

// ParseStructuredJSONLine parses a JSONL line using an optional OutputParserSpec (or built-in fallback paths)
// and normalizes assistant text, tool calls, touched file paths, errors, and token usage.
func ParseStructuredJSONLine(line []byte, spec *OutputParserSpec, usage *UsageMetrics) ParsedOutputEvent {
	var ev ParsedOutputEvent
	if bytes.IndexByte(line, '{') < 0 {
		return ev
	}
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ev
	}
	if isKeepaliveJSONLine(trimmed) {
		return ev
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return ev
	}

	compiled := compiledOutputParserFor(spec)

	for _, p := range compiled.errorPaths {
		if val, ok := lookupJSONPathParts(obj, p); ok {
			if msg := extractStringFromAny(val); msg != "" {
				ev.ModelErr = msg
				break
			}
		}
	}

	if usage != nil {
		var usageObj map[string]any
		for _, up := range compiled.usagePaths {
			if v, ok := lookupJSONPathParts(obj, up); ok {
				if m, ok := v.(map[string]any); ok {
					usageObj = m
					break
				}
			}
		}
		if usageObj != nil {
			usage.Input += int64FromAny(usageObj["input_tokens"]) + int64FromAny(usageObj["input"])
			usage.Output += int64FromAny(usageObj["output_tokens"]) + int64FromAny(usageObj["output"])
			usage.CacheRead += int64FromAny(usageObj["cache_read_input_tokens"]) + int64FromAny(usageObj["cacheRead"]) + int64FromAny(usageObj["cache_read"])
			usage.CacheWrite += int64FromAny(usageObj["cache_creation_input_tokens"]) + int64FromAny(usageObj["cacheWrite"]) + int64FromAny(usageObj["cache_write"])
			if cache, ok := usageObj["cache"].(map[string]any); ok {
				usage.CacheRead += int64FromAny(cache["read"])
				usage.CacheWrite += int64FromAny(cache["write"])
			}
		}
	}

	for _, p := range compiled.textPaths {
		if val, ok := lookupJSONPathParts(obj, p); ok {
			if txt := extractTextFromAny(val); txt != "" {
				ev.Text = txt
				break
			}
		}
	}

	for _, p := range compiled.toolPaths {
		if val, ok := lookupJSONPathParts(obj, p); ok {
			if tool := extractStringFromAny(val); tool != "" {
				ev.ToolName = tool
				break
			}
		}
	}
	for _, p := range compiled.filePaths {
		if val, ok := lookupJSONPathParts(obj, p); ok {
			if fp := extractStringFromAny(val); fp != "" {
				ev.FilePath = fp
				break
			}
		}
	}

	if ev.ToolName == "" {
		if msg, ok := obj["message"].(map[string]any); ok {
			if arr, ok := msg["content"].([]any); ok {
				for _, item := range arr {
					part, ok := item.(map[string]any)
					if !ok {
						continue
					}
					if pt, _ := part["type"].(string); pt == "tool_use" {
						if name, _ := part["name"].(string); name != "" {
							ev.ToolName = name
							if inp, ok := part["input"].(map[string]any); ok && ev.FilePath == "" {
								for _, fk := range []string{"file_path", "path", "target_file"} {
									if fp, _ := inp[fk].(string); fp != "" {
										ev.FilePath = fp
										break
									}
								}
							}
							break
						}
					}
				}
			}
		}
	}

	if ev.ToolName != "" {
		if ev.FilePath != "" {
			ev.Milestone = fmt.Sprintf("tool:%s %s", ev.ToolName, filepath.Base(ev.FilePath))
		} else {
			ev.Milestone = "tool:" + ev.ToolName
		}
	} else if typ, ok := obj["type"].(string); ok && typ != "" {
		if name, ok := obj["name"].(string); ok && name != "" {
			ev.Milestone = typ + " " + name
		}
	}
	return ev
}

func parseGenericJSONLine(line []byte, usage *UsageMetrics) (text, milestone, modelErr string) {
	ev := ParseStructuredJSONLine(line, nil, usage)
	return ev.Text, ev.Milestone, ev.ModelErr
}

func lookupJSONPath(obj map[string]any, path string) (any, bool) {
	return lookupJSONPathParts(obj, strings.Split(path, "."))
}

func lookupJSONPathParts(obj map[string]any, parts []string) (any, bool) {
	var cur any = obj
	for _, part := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		val, exists := m[part]
		if !exists || val == nil {
			return nil, false
		}
		cur = val
	}
	return cur, true
}

func extractStringFromAny(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case map[string]any:
		if msg, ok := x["message"].(string); ok {
			return strings.TrimSpace(msg)
		}
	}
	return ""
}

func extractTextFromAny(v any) string {
	switch x := v.(type) {
	case string:
		if strings.TrimSpace(x) != "" {
			return x
		}
	case []any:
		var sb strings.Builder
		for _, item := range x {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := part["type"].(string); t == "" || t == "text" {
				if txt, _ := part["text"].(string); txt != "" {
					sb.WriteString(txt)
				}
			}
		}
		return sb.String()
	}
	return ""
}

func int64FromAny(v any) int64 {
	if f, ok := v.(float64); ok {
		return int64(f)
	}
	return 0
}

// ExtractMilestoneFromEvent extracts a compact milestone string from a pi JSONL event.
func ExtractMilestoneFromEvent(ev map[string]any) string {
	typ, _ := ev["type"].(string)
	switch typ {
	case "tool_execution_start":
		toolName, _ := ev["toolName"].(string)
		if toolName == "" {
			toolName, _ = ev["tool"].(string)
		}
		if toolName != "" {
			return fmt.Sprintf("tool:%s", toolName)
		}
	case "tool_call":
		if name, _ := ev["name"].(string); name != "" {
			return fmt.Sprintf("tool:%s", name)
		}
	case "turn_start":
		return "thinking"
	case "message_start":
		return "responding"
	}
	return ""
}

// ExtractUsageFromEvent extracts token metrics from a pi JSONL event.
func ExtractUsageFromEvent(ev map[string]any) (UsageMetrics, bool) {
	var u UsageMetrics
	var raw map[string]any
	if m, ok := ev["usage"].(map[string]any); ok {
		raw = m
	} else if msg, ok := ev["message"].(map[string]any); ok {
		if m, ok := msg["usage"].(map[string]any); ok {
			raw = m
		}
	}
	if raw == nil {
		return u, false
	}
	u.Input = anyToInt64(raw["input"]) + anyToInt64(raw["input_tokens"])
	u.Output = anyToInt64(raw["output"]) + anyToInt64(raw["output_tokens"])
	u.CacheRead = anyToInt64(raw["cacheRead"]) + anyToInt64(raw["cache_read"])
	u.CacheWrite = anyToInt64(raw["cacheWrite"]) + anyToInt64(raw["cache_write"])
	return u, true
}

// ExtractAssistantTextFromEvent extracts assistant text from a pi JSONL event.
func ExtractAssistantTextFromEvent(ev map[string]any) string {
	msg, ok := ev["message"].(map[string]any)
	if !ok {
		return ""
	}
	role, _ := msg["role"].(string)
	if role != "assistant" {
		return ""
	}
	content, ok := msg["content"].([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, item := range content {
		part, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := part["type"].(string); t == "text" {
			if txt, _ := part["text"].(string); txt != "" {
				sb.WriteString(txt)
			}
		}
	}
	return sb.String()
}

// FormatReadableLogLines converts pi/structured JSONL worker log lines into
// human-readable session lines. Non-JSON and unparsable lines pass through verbatim.
func FormatReadableLogLines(lines []string) []string {
	if lines == nil {
		return nil
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, formatReadableLogLine(line)...)
	}
	return out
}

func formatReadableLogLine(line string) []string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || trimmed[0] != '{' {
		return []string{line}
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return []string{line}
	}
	if isKeepaliveJSONLine([]byte(trimmed)) {
		return nil
	}
	typ, _ := ev["type"].(string)
	var out []string
	switch typ {
	case "tool_execution_start":
		name, _ := ev["toolName"].(string)
		if name == "" {
			name, _ = ev["tool"].(string)
		}
		target := summarizeToolArgsMap(ev)
		if name != "" {
			if target != "" {
				out = append(out, "[tool] "+name+": "+target)
			} else {
				out = append(out, "[tool] "+name)
			}
		}
	case "tool_execution_end":
		name, _ := ev["toolName"].(string)
		if name == "" {
			name, _ = ev["tool"].(string)
		}
		isErr, _ := ev["isError"].(bool)
		status := "ok"
		if isErr {
			status = "failed"
		}
		label := "[tool] " + status
		if name != "" {
			label = "[tool] " + name + " " + status
		}
		if dur := anyToInt64(ev["durationMs"]); dur > 0 {
			label += fmt.Sprintf(" (%.0fms)", float64(dur))
		} else if durF, ok := ev["durationMs"].(float64); ok && durF > 0 {
			label += fmt.Sprintf(" (%.0fms)", durF)
		}
		out = append(out, label)
		if isErr {
			if msg, _ := ev["errorMessage"].(string); strings.TrimSpace(msg) != "" {
				out = append(out, "[error] "+strings.TrimSpace(msg))
			}
		}
	case "message_end", "turn_end":
		if txt := ExtractAssistantTextFromEvent(ev); strings.TrimSpace(txt) != "" {
			for _, l := range strings.Split(strings.TrimRight(txt, "\n"), "\n") {
				out = append(out, "[assistant] "+strings.TrimRight(l, "\r"))
			}
		}
		if msg, ok := ev["message"].(map[string]any); ok {
			if stop, _ := msg["stopReason"].(string); stop == "error" {
				errMsg, _ := msg["errorMessage"].(string)
				if strings.TrimSpace(errMsg) == "" {
					errMsg = "assistant stopped with error"
				}
				out = append(out, "[error] "+strings.TrimSpace(errMsg))
			} else if errMsg, _ := msg["errorMessage"].(string); strings.TrimSpace(errMsg) != "" {
				out = append(out, "[error] "+strings.TrimSpace(errMsg))
			}
		}
		if u, ok := ExtractUsageFromEvent(ev); ok {
			out = append(out, formatUsageLine(u))
		}
		if typ == "turn_end" && len(out) == 0 {
			out = append(out, "[turn] end")
		}
	case "session_start", "agent_start":
		out = append(out, "[session] start")
	case "session_end", "agent_end":
		if u, ok := ExtractUsageFromEvent(ev); ok {
			out = append(out, formatUsageLine(u))
		}
		out = append(out, "[session] end")
	default:
		if ms := ExtractMilestoneFromEvent(ev); ms != "" {
			out = append(out, "[session] "+strings.TrimPrefix(ms, "tool:"))
			if strings.HasPrefix(ms, "tool:") {
				out[len(out)-1] = "[tool] " + strings.TrimPrefix(ms, "tool:")
				if target := summarizeToolArgsMap(ev); target != "" {
					out[len(out)-1] += ": " + target
				}
			}
		}
	}
	// Generic structured fallback for events not fully handled above.
	if len(out) == 0 {
		var usage UsageMetrics
		parsed := ParseStructuredJSONLine([]byte(trimmed), nil, &usage)
		if parsed.ModelErr != "" {
			out = append(out, "[error] "+parsed.ModelErr)
		}
		if parsed.ToolName != "" {
			label := "[tool] " + parsed.ToolName
			if parsed.FilePath != "" {
				label += ": " + parsed.FilePath
			}
			out = append(out, label)
		} else if parsed.Milestone != "" {
			out = append(out, "[tool] "+strings.TrimPrefix(parsed.Milestone, "tool:"))
		}
		if strings.TrimSpace(parsed.Text) != "" {
			for _, l := range strings.Split(strings.TrimRight(parsed.Text, "\n"), "\n") {
				out = append(out, "[assistant] "+strings.TrimRight(l, "\r"))
			}
		}
		if u, ok := ExtractUsageFromEvent(ev); ok && (u.Input != 0 || u.Output != 0 || u.CacheRead != 0 || u.CacheWrite != 0) {
			out = append(out, formatUsageLine(u))
		}
	}
	if len(out) == 0 {
		// Recognized JSONL event with no readable payload (e.g. lifecycle pings):
		// drop it rather than leaking raw JSON, unless it has an unknown type
		// with a name/type worth showing.
		if typ != "" && (typ == "turn_start" || typ == "message_start" || typ == "message_end" || typ == "turn_end") {
			return nil
		}
		return []string{line}
	}
	return out
}

func formatUsageLine(u UsageMetrics) string {
	return fmt.Sprintf("[usage] input=%d output=%d cacheRead=%d cacheWrite=%d total=%d", u.Input, u.Output, u.CacheRead, u.CacheWrite, u.Input+u.Output+u.CacheRead+u.CacheWrite)
}

func summarizeToolArgsMap(ev map[string]any) string {
	var args any
	if v, ok := ev["args"]; ok {
		args = v
	} else if v, ok := ev["arguments"]; ok {
		args = v
	} else if v, ok := ev["input"]; ok {
		args = v
	}
	if args == nil {
		return ""
	}
	if s, ok := args.(string); ok && strings.TrimSpace(s) != "" {
		return TruncateOneLine(s, 80)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return ""
	}
	return SummarizeToolArgs(raw)
}

func anyToInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	default:
		return 0
	}
}

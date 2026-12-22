package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ConfigSnippet renders an MCP client configuration snippet pointing at binPath.
func ConfigSnippet(client, binPath, repoRoot string) (string, error) {
	if strings.TrimSpace(binPath) == "" {
		binPath = "takt"
	}
	args := []string{"mcp"}
	if strings.TrimSpace(repoRoot) != "" {
		args = append(args, "--repo", repoRoot, "--lock-repo")
	}

	switch strings.ToLower(strings.TrimSpace(client)) {
	case "antigravity", "claude", "cursor", "generic", "":
		cfg := map[string]any{
			"mcpServers": map[string]any{
				"takt": map[string]any{
					"command": binPath,
					"args":    args,
				},
			},
		}
		data, err := json.MarshalIndent(cfg, "", "  ")
		return string(data) + "\n", err
	case "codex":
		quoted := make([]string, len(args))
		for i, a := range args {
			quoted[i] = fmt.Sprintf("%q", a)
		}
		return fmt.Sprintf("[mcp_servers.takt]\ncommand = %q\nargs = [%s]\n", binPath, strings.Join(quoted, ", ")), nil
	case "opencode":
		cmd := append([]string{binPath}, args...)
		cfg := map[string]any{
			"mcp": map[string]any{
				"takt": map[string]any{
					"type":    "local",
					"command": cmd,
					"enabled": true,
				},
			},
		}
		data, err := json.MarshalIndent(cfg, "", "  ")
		return string(data) + "\n", err
	default:
		return "", fmt.Errorf("unknown client %q: supported values are antigravity, claude, codex, cursor, opencode, generic", client)
	}
}

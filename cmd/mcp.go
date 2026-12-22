package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/synt4xer/takt/internal/mcp"
)

func newMCPCmd(ctx context.Context) *cobra.Command {
	var repoRoot string
	var lockRepo bool

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run takt as a stdio MCP server for external agent harnesses",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root := repoRoot
			if root == "" {
				var err error
				root, err = os.Getwd()
				if err != nil {
					return fmt.Errorf("getwd: %w", err)
				}
			}
			absRoot, err := filepath.Abs(root)
			if err != nil {
				return fmt.Errorf("abs repo root: %w", err)
			}
			exe, err := os.Executable()
			if err != nil {
				exe = "takt"
			}
			srv := mcp.NewServer(absRoot, exe, resolveVersion(version, nil))
			_ = lockRepo
			return srv.Serve(ctx, os.Stdin, os.Stdout)
		},
	}
	cmd.Flags().StringVar(&repoRoot, "repo", "", "Repository root directory (defaults to current working directory)")
	cmd.Flags().BoolVar(&lockRepo, "lock-repo", false, "Pin MCP tool execution to --repo directory (always enforced)")

	cmd.AddCommand(newMCPConfigCmd())
	return cmd
}

func newMCPConfigCmd() *cobra.Command {
	var client string
	var repoRoot string
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Print MCP server configuration snippet for a client harness",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			exe, err := os.Executable()
			if err != nil {
				exe = "takt"
			}
			snippet, err := mcp.ConfigSnippet(client, exe, repoRoot)
			if err != nil {
				return err
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), snippet)
			return err
		},
	}
	cmd.Flags().StringVar(&client, "client", "antigravity", "Target client: antigravity, claude, codex, cursor, opencode, generic")
	cmd.Flags().StringVar(&repoRoot, "repo", "", "Optional repository root to pin in args")
	return cmd
}

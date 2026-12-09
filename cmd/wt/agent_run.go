package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/localmcp"
	"github.com/spf13/cobra"
)

func agentRunCmd() *cobra.Command {
	var agentName, model, cwd, label, key string
	var timeout int
	cmd := &cobra.Command{
		Use:   "run PROMPT",
		Short: "Start a durable agent run and print its run and session IDs as JSON",
		Args:  cobra.ExactArgs(1),
		Example: "  wt agent run --agent codex 'Summarize this project'\n" +
			"  wt agent wait-any RUN_ID\n" +
			"  wt agent result RUN_ID",
	}
	client := agentToolClientFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		path, err := filepath.Abs(cwd)
		if err != nil {
			return err
		}
		return writeAgentToolResult(cmd, *client, "agent_run", map[string]any{
			"prompt": args[0], "agent": agentName, "cwd": path, "model": model,
			"label": label, "idempotency_key": key, "timeout_seconds": timeout,
		})
	}
	flags := cmd.Flags()
	flags.StringVar(&agentName, "agent", "", "agent adapter (required)")
	flags.StringVar(&model, "model", "", "override the provider model")
	flags.StringVarP(&cwd, "cwd", "C", "", "working directory (default: current directory)")
	flags.StringVar(&label, "label", "", "short label for the run")
	flags.StringVar(&key, "idempotency-key", "", "retry key for this run admission")
	flags.IntVar(&timeout, "timeout", 0, "provider timeout in seconds (0 means no deadline, otherwise at least 10)")
	_ = cmd.MarkFlagRequired("agent")
	return cmd
}

func agentRunIDCmd(action string) *cobra.Command {
	cmd := &cobra.Command{Use: action + " RUN_ID", Args: cobra.ExactArgs(1)}
	client := agentToolClientFlag(cmd)
	switch action {
	case "result":
		cmd.Short = "Read a completed agent run's result as JSON"
		maxChars := cmd.Flags().Int("max-chars", 50000, "maximum result length in characters (1–200000)")
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			return writeAgentToolResult(cmd, *client, "agent_result", map[string]any{
				"run_id": args[0], "max_chars": *maxChars,
			})
		}
	case "stop":
		cmd.Short = "Stop an agent run and print its cleanup status as JSON"
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			return writeAgentToolResult(cmd, *client, "agent_stop", map[string]any{"run_id": args[0]})
		}
	}
	return cmd
}

func agentToolClientFlag(cmd *cobra.Command) *string {
	return cmd.Flags().String("client", "", "local MCP client name (or WT_MCP_CLIENT)")
}

func writeAgentToolResult(cmd *cobra.Command, client, tool string, input map[string]any) error {
	dir, err := config.StateDir()
	if err != nil {
		return err
	}
	client = strings.TrimSpace(client)
	if client == "" {
		client = strings.TrimSpace(os.Getenv("WT_MCP_CLIENT"))
	}
	arguments, err := json.Marshal(input)
	if err != nil {
		return err
	}
	result, err := localmcp.CallLocalWingTool(cmd.Context(), dir, client, tool, arguments)
	if err != nil {
		return err
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
}

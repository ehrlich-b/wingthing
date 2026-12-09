package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ehrlich-b/wingthing/internal/cmdutil"
	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/localmcp"
	"github.com/ehrlich-b/wingthing/internal/store"
	"github.com/spf13/cobra"
)

// Bootstrap is deliberately output-only: it does not edit clients.yaml, add
// grants, copy provider credentials, or select a different Wingthing state dir.
func conversationCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "conversation", Short: "Inspect persistent parent and child conversations"}
	var client string
	cmd.PersistentFlags().StringVar(&client, "client", "default", "existing local MCP owner/client")
	list := &cobra.Command{Use: "list", Short: "List conversations owned by this client", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		server := &localmcp.Server{Version: version, Cfg: cfg, Principal: client, Logs: os.Stderr}
		result, err := server.ToolConversationList(json.RawMessage(`{}`))
		if err != nil {
			return err
		}
		return writeSessionJSON(result)
	}}
	var after int64
	read := &cobra.Command{Use: "read <conversation>", Short: "Read the conversation tree and delivered state", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		server := &localmcp.Server{Version: version, Cfg: cfg, Principal: client, Logs: os.Stderr}
		input, _ := json.Marshal(map[string]any{"conversation_id": args[0], "after_cursor": after})
		result, err := server.ToolConversationRead(cmd.Context(), input)
		if err != nil {
			return err
		}
		return writeSessionJSON(result)
	}}
	read.Flags().Int64Var(&after, "after-cursor", 0, "return durable state deliveries after this cursor")
	var provider string
	bootstrap := &cobra.Command{Use: "bootstrap <conversation>", Short: "Print conversation-bound MCP configuration for Claude Code or Codex", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if provider != "claude" && provider != "codex" {
			return fmt.Errorf("unknown MCP provider %q (use claude or codex)", provider)
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		db, err := store.Open(cfg.DBPath())
		if err != nil {
			return err
		}
		defer cmdutil.CloseWithLog("conversation bootstrap store", db)
		c, err := db.GetConversation(client, args[0])
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("conversation not found or not owned by caller")
		}
		if err != nil {
			return err
		}
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		argv := []string{"mcp", "stdio", "--client", client, "--conversation", c.ID}
		state := filepath.Clean(cfg.Dir)
		if provider == "codex" {
			quoted := make([]string, len(argv))
			for i, arg := range argv {
				quoted[i] = mcpTOMLString(arg)
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "[mcp_servers.wingthing]\ncommand = %s\nargs = [%s]\n\n[mcp_servers.wingthing.env]\nWINGTHING_DIR = %s\n",
				mcpTOMLString(executable), strings.Join(quoted, ", "), mcpTOMLString(state))
			return err
		}
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(map[string]any{
			"mcpServers": map[string]any{"wingthing": map[string]any{
				"command": executable, "args": argv, "env": map[string]string{"WINGTHING_DIR": state},
			}},
		})
	}}
	list.Flags().Bool("json", true, "print structured inventory")
	read.Flags().Bool("json", true, "print structured conversation tree")
	bootstrap.Flags().Bool("json", true, "print Claude Code MCP configuration as JSON")
	bootstrap.Flags().StringVar(&provider, "provider", "claude", "MCP configuration format: claude (JSON) or codex (TOML)")
	cmd.AddCommand(list, read, bootstrap, conversationWakeCmd(&client))
	cmd.AddCommand(conversationBrokerCmds()...)
	return cmd
}

// JSON strings use the TOML basic-string escapes except for these control bytes.
func mcpTOMLString(value string) string {
	encoded, _ := json.Marshal(value)
	return strings.ReplaceAll(string(encoded), "\x7f", "\\u007f")
}

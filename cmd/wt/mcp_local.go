package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/controlsocket"
	"github.com/ehrlich-b/wingthing/internal/localmcp"
	"github.com/spf13/cobra"
)

const mcpNoAutostartEnv = "WT_MCP_NO_AUTOSTART"

func mcpCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Connect agents with wt mcp stdio or wt mcp install",
	}
	var clientName string
	var conversationID string
	var executionID string
	var hostMailbox string
	var profile string
	var unsandboxed bool
	var noAutostart bool
	stdioCmd := &cobra.Command{
		Use:          "stdio",
		SilenceUsage: true,
		Short:        "Run the local Wingthing MCP server over stdin/stdout",
		Long: "Run a newline-delimited MCP server that lets a local LLM client discover agents, " +
			"control persistent terminals and run agents through a local wing. Starts a local-only wing if needed.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if profile != "full" && profile != "core" {
				return errors.New("--profile must be full or core")
			}
			if hostMailbox != "" || executionID != "" {
				if profile == "core" {
					return errors.New("--profile core requires a local wing connection")
				}
				// A sandboxed parent's injected client. It forwards to the host
				// broker registered for this execution and never opens Wingthing
				// state; --client is informational, authority is host-captured.
				if hostMailbox == "" || executionID == "" || conversationID == "" || unsandboxed {
					return errors.New("--host-mailbox requires --conversation and --execution and cannot be combined with --unsandboxed")
				}
				return localmcp.ServeConversationMailboxClient(cmd.Context(), os.Stdin, os.Stdout, hostMailbox, conversationID, executionID)
			}
			dir, err := config.StateDir()
			if err != nil {
				return err
			}
			name := strings.TrimSpace(clientName)
			if name == "" {
				name = strings.TrimSpace(os.Getenv("WT_MCP_CLIENT"))
			}
			hello := controlsocket.Hello{Client: name, Conversation: conversationID, Unsandboxed: unsandboxed}
			isCodexSmoke := name == "codex" && os.Getenv(mcpNoAutostartEnv) == "1"
			autostart := !noAutostart && !isCodexSmoke && conversationID == ""
			client, err := connectLocalWing(cmd.Context(), dir, hello, autostart, func() {
				fmt.Fprintln(cmd.ErrOrStderr(), "Started a local-only wing.")
			})
			if err != nil {
				return localmcp.LocalStdioConnectError(conversationID, err)
			}
			defer client.Close()
			return localmcp.ServeLocalWingStdio(cmd.Context(), version, client, profile, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	stdioCmd.Flags().BoolVar(&noAutostart, "no-autostart", false, "require an already running local wing")
	stdioCmd.Flags().StringVar(&profile, "profile", "full", "local wing tool profile: full or core")
	stdioCmd.Flags().StringVar(&clientName, "client", "", "local MCP principal name (or WT_MCP_CLIENT)")
	stdioCmd.Flags().StringVar(&conversationID, "conversation", "", "bind child launches to an existing owner conversation")
	stdioCmd.Flags().StringVar(&executionID, "execution", "", "exact parent execution session served by --host-mailbox")
	stdioCmd.Flags().StringVar(&hostMailbox, "host-mailbox", "", "forward to the host broker registered for this parent execution")
	stdioCmd.Flags().BoolVar(&unsandboxed, "unsandboxed", false, "request the outer VM/container boundary (requires allow_unsandboxed in wing.yaml)")
	cmd.AddCommand(stdioCmd)
	cmd.AddCommand(installMCPCmd(), connectMCPCmd(), inspectMCPCmd())
	return cmd
}

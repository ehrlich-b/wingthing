package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/onboarding"
	"github.com/spf13/cobra"
)

func setupCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{Use: "setup", Short: "Detect local agents and show their user-terminal setup commands", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			agents := onboarding.DiscoverRegistered()
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(agents)
			}
			out := cmd.OutOrStdout()
			binary := config.BinaryName()
			fmt.Fprintf(out, "Install and sign in to your agent in a terminal. Start a local wing with %s wing start --local-only.\n", binary)
			for _, a := range agents {
				found := a.Path
				if found == "" {
					found = "not installed"
				}
				fmt.Fprintf(out, "%s: %s\n", a.Name, found)
				if a.Installer != "" {
					fmt.Fprintf(out, "  Source: %s\n  Install: %s\n  Sign in: %s %s\n", a.Source, a.Installer, a.ID, strings.Join(a.Login, " "))
				}
				if a.ID == "claude" || a.ID == "codex" {
					fmt.Fprintf(out, "  MCP setup: %s mcp install %s\n", binary, a.ID)
				}
			}
			return nil
		}}
	cmd.Flags().BoolVar(&asJSON, "json", false, "structured local agent discovery")
	return cmd
}

// Codex keeps the existing generic egg policy and persistent attachment path.
func codexCmd() *cobra.Command {
	cmd := eggCmd()
	cmd.RemoveCommand(cmd.Commands()...)
	run := cmd.RunE
	cmd.Use = "codex [--cwd DIR] [--name NAME] [-- codex args]"
	cmd.Aliases = nil
	cmd.Short = "Start and attach to a persistent Codex session"
	cmd.Example = "  wt codex --cwd /path/to/project --name review"
	cmd.RunE = func(c *cobra.Command, args []string) error { return run(c, append([]string{"codex"}, args...)) }
	return cmd
}

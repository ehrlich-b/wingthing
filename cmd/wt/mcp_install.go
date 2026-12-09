package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/ehrlich-b/wingthing/internal/config"
	remotepkg "github.com/ehrlich-b/wingthing/internal/remote"
	"github.com/spf13/cobra"
)

func installMCPCmd() *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:       "install claude|codex",
		Short:     "Register Wingthing in an agent's MCP configuration and smoke-test the connection",
		Long:      "Register local stdio MCP in Claude Code's user configuration or in Codex. Start a wing with wt wing start --local-only before installing so the smoke can reach it.",
		Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		ValidArgs: []string{"claude", "codex"},
		RunE: func(cmd *cobra.Command, args []string) error {
			provider := args[0]
			executable, err := os.Executable()
			if err != nil {
				return err
			}
			dir, err := config.StateDir()
			if err != nil {
				return err
			}
			dir, err = filepath.Abs(dir)
			if err != nil {
				return err
			}
			serverArgs := []string{"mcp", "stdio", "--client", provider}
			stateEnv := "WINGTHING_DIR=" + dir
			add := []string{"mcp", "add", "--env", stateEnv, "wingthing", "--", executable}
			if provider == "claude" {
				// Claude's variadic --env must follow the server name.
				add = []string{"mcp", "add", "--scope", "user", "wingthing", "--env", stateEnv, "--", executable}
			}
			add = append(add, serverArgs...)
			out := cmd.OutOrStdout()
			if dryRun {
				words := append([]string{provider}, add...)
				for i, word := range words {
					words[i] = remotepkg.ShellQuote(word)
				}
				_, err := fmt.Fprintln(out, strings.Join(words, " "))
				return err
			}

			registration := exec.CommandContext(cmd.Context(), provider, add...)
			registration.Stdout, registration.Stderr = out, cmd.ErrOrStderr()
			if err := registration.Run(); err != nil {
				return fmt.Errorf("register Wingthing with %s: %w", provider, err)
			}
			if provider == "codex" {
				if err := smokeCodexRegistration(cmd.Context(), executable, serverArgs, dir); err != nil {
					return fmt.Errorf("MCP smoke failed after registering with codex: %w", err)
				}
			}
			smokeArgs := append(append([]string(nil), serverArgs...), "--no-autostart")
			if err := smokeMCPStdio(cmd.Context(), executable, smokeArgs, stateEnv, cmd.ErrOrStderr()); err != nil {
				return fmt.Errorf("MCP smoke failed after registering with %s: %w", provider, err)
			}
			if provider == "claude" {
				if err := smokeClaudeRegistration(cmd.Context()); err != nil {
					return fmt.Errorf("MCP smoke failed after registering with claude: %w", err)
				}
			}
			_, err = fmt.Fprintln(out, "MCP smoke passed (initialize and wingthing_capabilities).")
			return err
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the registration command without making changes")
	return cmd
}

// Codex merges trusted project configuration over its user registration. Verify
// the effective server before smoking the same command with autostart disabled.
func smokeCodexRegistration(ctx context.Context, executable string, args []string, stateDir string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "codex", "mcp", "get", "wingthing", "--json").Output()
	if err != nil {
		return fmt.Errorf("codex mcp get wingthing: %w", err)
	}
	var server struct {
		Name      string `json:"name"`
		Enabled   bool   `json:"enabled"`
		Transport struct {
			Type    string            `json:"type"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			EnvVars []string          `json:"env_vars"`
			CWD     *string           `json:"cwd"`
		} `json:"transport"`
		EnabledTools   []string `json:"enabled_tools"`
		DisabledTools  []string `json:"disabled_tools"`
		StartupTimeout *float64 `json:"startup_timeout_sec"`
	}
	if err := json.Unmarshal(output, &server); err != nil {
		return fmt.Errorf("decode codex mcp get wingthing: %w", err)
	}
	t := server.Transport
	if server.Name != "wingthing" || !server.Enabled || t.Type != "stdio" || t.Command != executable ||
		!reflect.DeepEqual(t.Args, args) || !reflect.DeepEqual(t.Env, map[string]string{"WINGTHING_DIR": stateDir}) ||
		len(t.EnvVars) != 0 || t.CWD != nil || server.EnabledTools != nil || len(server.DisabledTools) != 0 {
		return fmt.Errorf("Codex does not resolve to the installed Wingthing server in this directory; check project configuration")
	}
	// The direct stdio smoke cannot prove that Codex can initialize within a
	// customized startup deadline, including zero. Fail closed instead of
	// reporting a connection that the provider may be unable to establish.
	if server.StartupTimeout != nil {
		return fmt.Errorf("cannot verify Codex connection with a customized startup_timeout_sec; remove the override and retry")
	}
	return nil
}

// Claude may prefer a project-local server over the newly registered user server.
// Check its own resolution and connection status in the caller's working directory.
func smokeClaudeRegistration(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "claude", "mcp", "get", "wingthing").CombinedOutput()
	if err != nil {
		return fmt.Errorf("claude mcp get wingthing: %w: %s", err, strings.TrimSpace(string(output)))
	}
	var userScope, connected bool
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		userScope = userScope || strings.HasPrefix(line, "Scope: User config ")
		connected = connected || line == "Status: ✔ Connected"
	}
	if !userScope || !connected {
		return fmt.Errorf("Claude did not connect to the installed user server in this directory: %s", strings.TrimSpace(string(output)))
	}
	return nil
}

func smokeMCPStdio(ctx context.Context, binary string, args []string, stateEnv string, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, binary, args...)
	child.Env = append(os.Environ(), stateEnv)
	child.Stderr = stderr
	in, err := child.StdinPipe()
	if err != nil {
		return err
	}
	out, err := child.StdoutPipe()
	if err != nil {
		_ = in.Close()
		return err
	}
	defer out.Close()
	defer in.Close()
	if err := child.Start(); err != nil {
		return err
	}
	defer func() {
		if child.ProcessState == nil {
			cancel()
			_ = child.Wait()
		}
	}()

	encoder, decoder := json.NewEncoder(in), json.NewDecoder(out)
	call := func(id int, method string, params map[string]any) (map[string]any, error) {
		request := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
		if err := encoder.Encode(request); err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		var response struct {
			Version string         `json:"jsonrpc"`
			ID      int            `json:"id"`
			Result  map[string]any `json:"result"`
			Error   *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := decoder.Decode(&response); err != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		if response.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, response.Error.Message)
		}
		if response.Version != "2.0" || response.ID != id || response.Result == nil {
			return nil, fmt.Errorf("%s returned an invalid response", method)
		}
		return response.Result, nil
	}
	const protocol = "2025-06-18"
	init, err := call(1, "initialize", map[string]any{
		"protocolVersion": protocol, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "wt-mcp-install", "version": version},
	})
	if err != nil {
		return err
	}
	server, _ := init["serverInfo"].(map[string]any)
	if init["protocolVersion"] != protocol || server["name"] != "wingthing-local" {
		return fmt.Errorf("unexpected MCP initialize result")
	}
	if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return err
	}
	result, err := call(2, "tools/call", map[string]any{"name": "wingthing_capabilities", "arguments": map[string]any{}})
	if err != nil {
		return err
	}
	capabilities, _ := result["structuredContent"].(map[string]any)
	if result["isError"] == true || capabilities["control_contract"] == nil {
		return fmt.Errorf("wingthing_capabilities did not return a control contract: %v", result["content"])
	}
	if err := in.Close(); err != nil {
		return err
	}
	return child.Wait()
}

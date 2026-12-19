package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/ehrlich-b/wingthing/internal/agent"
	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/controlsocket"
	"github.com/ehrlich-b/wingthing/internal/sandbox"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

var wellKnownEnvKeys = []struct {
	name    string
	envVar  string
	enables string
}{
	{"openai", "OPENAI_API_KEY", "embeddings, agents"},
	{"anthropic", "ANTHROPIC_API_KEY", "agents"},
	{"google", "GEMINI_API_KEY", "agents"},
	{"google", "GOOGLE_API_KEY", "agents"},
}

type wellKnownCLI struct {
	name    string
	cmd     string
	enables string
}

var wellKnownCLIs = func() []wellKnownCLI {
	definitions := agent.Definitions()
	result := make([]wellKnownCLI, 0, len(definitions)+1)
	for _, definition := range definitions {
		enables := "agents"
		if definition.Name == "ollama" {
			enables = "agents, embeddings"
		}
		result = append(result, wellKnownCLI{name: definition.Name, cmd: definition.Command, enables: enables})
	}
	return result
}()

func doctorCLIs(goos string) []wellKnownCLI {
	if goos == "linux" {
		return append(wellKnownCLIs[:len(wellKnownCLIs):len(wellKnownCLIs)], wellKnownCLI{name: "strace", cmd: "strace", enables: "trace mode"})
	}
	return wellKnownCLIs
}

func doctorCmd() *cobra.Command {
	var fixFlag bool

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check available agents, embedders, and API keys",
		RunE: func(cmd *cobra.Command, args []string) error {
			if fixFlag {
				if config.Channel() == "preview" {
					return fmt.Errorf("preview does not install or replace host sandbox policy; run %s doctor for diagnostics and review a separate executable-specific host setup", config.BinaryName())
				}
				return doctorFix()
			}

			dir, err := config.StateDir()
			if err != nil {
				return err
			}
			cfg, cfgErr := config.ReadConfig()
			if cfgErr != nil && !doctorPermissionError(cfgErr) {
				return cfgErr
			}

			fmt.Println("wingthing doctor")
			fmt.Println()

			// CLI tools
			fmt.Println("CLI tools:")
			for _, c := range doctorCLIs(runtime.GOOS) {
				path, err := exec.LookPath(c.cmd)
				if err != nil {
					fmt.Printf("  %-12s not found\n", c.name)
				} else {
					if resolved, rErr := filepath.EvalSymlinks(path); rErr == nil && resolved != path {
						fmt.Printf("  %-12s %s -> %s\n", c.name, path, resolved)
					} else {
						fmt.Printf("  %-12s %s\n", c.name, path)
					}
				}
			}
			fmt.Println()

			// API keys
			fmt.Println("API keys:")
			for _, k := range wellKnownEnvKeys {
				val := lookupEnv(k.envVar)
				if val != "" {
					fmt.Printf("  %-20s set (%s)\n", k.envVar, k.enables)
				} else {
					fmt.Printf("  %-20s not set\n", k.envVar)
				}
			}
			fmt.Println()

			// Services
			fmt.Println("Services:")
			ollamaURL := "http://localhost:11434"
			if ollamaReachable(ollamaURL) {
				fmt.Printf("  %-12s reachable at %s\n", "ollama", ollamaURL)
			} else {
				fmt.Printf("  %-12s not reachable\n", "ollama")
			}
			if cfg != nil && cfg.RoostURL != "" {
				if roostReachable(cfg.RoostURL) {
					fmt.Printf("  %-12s reachable at %s\n", "roost", cfg.RoostURL)
				} else {
					fmt.Printf("  %-12s not reachable at %s\n", "roost", cfg.RoostURL)
				}
			}
			fmt.Println()

			// Sandbox
			fmt.Println("Sandbox:")
			if ok, help := sandbox.CheckCapability(); ok {
				fmt.Printf("  %-12s available (%s)\n", runtime.GOOS, sandboxBackend())
			} else {
				fmt.Printf("  %-12s NOT AVAILABLE\n", runtime.GOOS)
				fmt.Printf("  %s\n", help)
			}
			fmt.Println()

			printSystemSection()

			printDoctorLocalWing(cmd.Context(), dir)
			printDoctorMCPRegistrations()

			fmt.Println("Config:")
			fmt.Printf("  dir:              %s\n", dir)
			if err := doctorStateAccess(dir); err != nil {
				fmt.Printf("  state directory %s is not writable: %v\n", dir, err)
			}
			if cfgErr != nil {
				fmt.Printf("  config unavailable: %v\n", cfgErr)
				return nil
			}
			installed := agent.Default(cfg.DefaultAgent, agent.Installed())
			switch {
			case installed == "" && cfg.DefaultAgent == "":
				fmt.Println("  default_agent:    none installed")
			case installed == "":
				fmt.Printf("  default_agent:    none installed (configured %s is not installed)\n", cfg.DefaultAgent)
			case installed != cfg.DefaultAgent:
				fmt.Printf("  default_agent:    %s (configured %s is not installed)\n", installed, cfg.DefaultAgent)
			default:
				fmt.Printf("  default_agent:    %s\n", installed)
			}
			fmt.Printf("  default_embedder: %s\n", cfg.DefaultEmbedder)
			if cfg.RoostURL != "" {
				fmt.Printf("  roost_url:        %s\n", cfg.RoostURL)
			}

			return nil
		},
	}

	cmd.Flags().BoolVar(&fixFlag, "fix", false, "auto-fix detected issues (may require sudo)")
	cmd.AddCommand(doctorLaunchPlanCmd())
	return cmd
}

func doctorPermissionError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS)
}

// Check the selected directory, or the existing parent that would need to
// create it. Access checks permissions without creating a probe file.
func doctorStateAccess(dir string) error {
	for candidate := filepath.Clean(dir); ; candidate = filepath.Dir(candidate) {
		info, err := os.Stat(candidate)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("%s is not a directory", candidate)
			}
			return unix.Access(candidate, unix.W_OK|unix.X_OK)
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(candidate) == candidate {
			return err
		}
	}
}

func printDoctorLocalWing(ctx context.Context, dir string) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	client, err := controlsocket.Dial(ctx, dir, controlsocket.Hello{})
	switch {
	case err == nil:
		_ = client.Close()
		fmt.Println("Local wing: running")
	case errors.Is(err, controlsocket.ErrNoLocalWing):
		fmt.Println("Local wing: not running")
	default:
		// A rejected MCP handshake still establishes that a wing is listening.
		var admission *controlsocket.AdmissionError
		if errors.As(err, &admission) {
			fmt.Println("Local wing: running (MCP access denied)")
		} else {
			fmt.Printf("Local wing: could not verify (%v)\n", err)
		}
	}
}

type doctorMCPServer struct {
	Command string   `json:"command" toml:"command"`
	Args    []string `json:"args" toml:"args"`
}

func (s doctorMCPServer) isWingthing() bool {
	binary := filepath.Base(s.Command)
	return (binary == "wt" || binary == config.BinaryName()) &&
		len(s.Args) >= 2 && s.Args[0] == "mcp" && (s.Args[1] == "stdio" || s.Args[1] == "connect")
}

func printDoctorMCPRegistrations() {
	fmt.Println("MCP registrations (user):")
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Printf("  unavailable: %v\n\n", err)
		return
	}
	codexHome := os.Getenv("CODEX_HOME")
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	var claude struct {
		Servers map[string]doctorMCPServer `json:"mcpServers"`
	}
	var codex struct {
		Servers map[string]doctorMCPServer `toml:"mcp_servers"`
	}
	claudeErr := readDoctorMCPConfig(filepath.Join(home, ".claude.json"), &claude, json.Unmarshal)
	codexErr := readDoctorMCPConfig(filepath.Join(codexHome, "config.toml"), &codex, toml.Unmarshal)
	printDoctorMCPRegistration("Claude Code", claude.Servers, claudeErr)
	printDoctorMCPRegistration("Codex", codex.Servers, codexErr)
	fmt.Println()
}

func readDoctorMCPConfig(path string, target any, decode func([]byte, any) error) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := decode(data, target); err != nil {
		return fmt.Errorf("could not parse %s", path)
	}
	return nil
}

func printDoctorMCPRegistration(name string, servers map[string]doctorMCPServer, err error) {
	if err != nil {
		fmt.Printf("  %s: could not verify (%v)\n", name, err)
		return
	}
	for _, server := range servers {
		if server.isWingthing() {
			fmt.Printf("  %s: registered\n", name)
			return
		}
	}
	fmt.Printf("  %s: not registered\n", name)
}

func ollamaReachable(baseURL string) bool {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(baseURL + "/api/tags")
	if err != nil {
		return false
	}
	if err := resp.Body.Close(); err != nil {
		return false
	}
	return resp.StatusCode == http.StatusOK
}

func lookupEnv(key string) string {
	return os.Getenv(key)
}

func roostReachable(roostURL string) bool {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(roostURL + "/health")
	if err != nil {
		return false
	}
	if err := resp.Body.Close(); err != nil {
		return false
	}
	return resp.StatusCode == http.StatusOK
}

func sandboxBackend() string {
	switch runtime.GOOS {
	case "darwin":
		return "seatbelt"
	case "linux":
		return "user namespaces + seccomp"
	default:
		return "unknown"
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/ehrlich-b/wingthing/internal/agent"
	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/control"
	"github.com/ehrlich-b/wingthing/internal/controlsocket"
	"github.com/ehrlich-b/wingthing/internal/store"
)

func surfaceCLI(args ...string) (string, error) {
	cmd := newRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestDogfoodRootHelp(t *testing.T) {
	homepage, err := os.ReadFile("../../internal/relay/templates/home.html")
	if err != nil {
		t.Fatal(err)
	}
	out, err := surfaceCLI("--help")
	if err != nil {
		t.Fatal(err)
	}
	previous := -1
	for _, heading := range []string{"Everyday", "Agents and MCP", "Machines and remote", "Admin"} {
		index := strings.Index(out, "\n"+heading+":\n")
		if index <= previous {
			t.Fatalf("missing or out-of-order %q section:\n%s", heading, out)
		}
		previous = index
	}
	everyday := strings.Split(strings.SplitN(out, "Everyday:\n", 2)[1], "\n\n")[0]
	for _, match := range regexp.MustCompile(`\bwt ([a-z][a-z-]*)\b`).FindAllStringSubmatch(string(homepage), -1) {
		if !strings.Contains(everyday, "\n  "+match[1]+" ") && !strings.HasPrefix(everyday, "  "+match[1]+" ") {
			t.Errorf("homepage command %s missing from Everyday:\n%s", match[0], everyday)
		}
	}
	for _, invocation := range []string{"wt wing start", "wt mcp stdio", "wt roost start"} {
		if !strings.Contains(everyday, invocation) {
			t.Errorf("homepage invocation %q missing from Everyday", invocation)
		}
	}
}

func TestDogfoodAgentCLI(t *testing.T) {
	state, err := os.MkdirTemp("", "wt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	state = filepath.Clean(state)
	t.Setenv("WINGTHING_DIR", state)
	t.Setenv("WT_MCP_CLIENT", "fixture-client")
	socket, err := controlsocket.Listen(t.Context(), state, "fixture-wing", func(hello controlsocket.Hello) (controlsocket.Welcome, controlsocket.Handler, error) {
		return controlsocket.Welcome{Principal: hello.Client}, func(_ context.Context, request control.DirectRequest) control.DirectResponse {
			return control.DirectResponse{Version: request.Version, ID: request.ID, Result: map[string]any{
				"tool": request.Tool, "arguments": request.Arguments, "client": hello.Client,
			}}
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.Close() })
	for _, tc := range []struct {
		args   []string
		tool   string
		fields map[string]any
	}{
		{[]string{"run", "fixture prompt", "--agent", "codex", "--cwd", state, "--idempotency-key", "fixture-key", "--timeout", "25"},
			"agent_run", map[string]any{"agent": "codex", "cwd": state, "prompt": "fixture prompt", "idempotency_key": "fixture-key", "timeout_seconds": float64(25)}},
		{[]string{"result", "fixture-run", "--max-chars", "100"},
			"agent_result", map[string]any{"run_id": "fixture-run", "max_chars": float64(100)}},
		{[]string{"stop", "fixture-run"}, "agent_stop", map[string]any{"run_id": "fixture-run"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			out, err := surfaceCLI(append([]string{"agent"}, tc.args...)...)
			var result struct {
				Tool      string         `json:"tool"`
				Client    string         `json:"client"`
				Arguments map[string]any `json:"arguments"`
			}
			if err != nil || json.Unmarshal([]byte(out), &result) != nil || result.Tool != tc.tool || result.Client != "fixture-client" {
				t.Fatalf("unexpected control result %q: %v", out, err)
			}
			for key, want := range tc.fields {
				if got := result.Arguments[key]; got != want {
					t.Errorf("argument %s = %v, want %v", key, got, want)
				}
			}
		})
	}
}

func TestDogfoodConversationHelp(t *testing.T) {
	for _, tc := range []struct{ subcommand, text string }{
		{"list", "List conversations owned by this client"},
		{"read", "Read the conversation tree and delivered state"},
		{"bootstrap", "Claude Code or Codex"},
	} {
		out, err := surfaceCLI("conversation", tc.subcommand, "--help")
		if err != nil || !strings.Contains(out, tc.text) {
			t.Errorf("%s help: %q, %v", tc.subcommand, out, err)
		}
	}
}

func TestDogfoodConversationBootstrap(t *testing.T) {
	state := t.TempDir()
	state = filepath.Clean(state)
	t.Setenv("WINGTHING_DIR", state)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, _, err := db.ReserveConversation(store.Conversation{
		ID: "fixture-conversation", OwnerID: "default", SessionID: "fixture-session",
		LaunchKey: "fixture-key", SpecDigest: "fixture-digest", Agent: "claude", CWD: state, WingID: "fixture-wing",
	}); err != nil {
		t.Fatal(err)
	}
	claude, err := surfaceCLI("conversation", "bootstrap", "fixture-conversation")
	var payload struct {
		Servers map[string]struct {
			Args []string
			Env  map[string]string
		} `json:"mcpServers"`
	}
	want := []string{"mcp", "stdio", "--client", "default", "--conversation", "fixture-conversation"}
	if err != nil || json.Unmarshal([]byte(claude), &payload) != nil ||
		!reflect.DeepEqual(payload.Servers["wingthing"].Args, want) || payload.Servers["wingthing"].Env["WINGTHING_DIR"] != state {
		t.Fatalf("invalid Claude config: %s %v", claude, err)
	}
	codex, err := surfaceCLI("conversation", "bootstrap", "fixture-conversation", "--provider", "codex")
	if err != nil || !strings.Contains(codex, "[mcp_servers.wingthing.env]") ||
		!strings.Contains(codex, `"--conversation", "fixture-conversation"`) || !strings.Contains(codex, state) {
		t.Fatalf("invalid Codex config: %s %v", codex, err)
	}
}

func TestDogfoodEggHelp(t *testing.T) {
	var names []string
	for _, definition := range agent.Definitions() {
		names = append(names, definition.Name)
	}
	out, err := surfaceCLI("egg", "--help")
	if err != nil || !strings.Contains(out, strings.Join(names, ", ")) || strings.Contains(out, "--model") || strings.Contains(out, "gpt-") {
		t.Fatalf("egg help: %q, %v", out, err)
	}
}

func TestDogfoodSetup(t *testing.T) {
	fakeBin := t.TempDir()
	t.Setenv("PATH", fakeBin)
	for _, definition := range agent.Definitions() {
		if err := os.WriteFile(filepath.Join(fakeBin, definition.Command), []byte("#!/bin/sh\nexit 42\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	out, err := surfaceCLI("setup", "--json")
	var agents []struct{ ID, Path string }
	if err != nil || json.Unmarshal([]byte(out), &agents) != nil || len(agents) != len(agent.Definitions()) {
		t.Fatalf("setup JSON: %q, %v", out, err)
	}
	for _, entry := range agents {
		definition, ok := agent.LookupDefinition(entry.ID)
		if !ok || entry.Path != filepath.Join(fakeBin, definition.Command) {
			t.Errorf("setup did not look up %s: %q", entry.ID, entry.Path)
		}
	}
	out, err = surfaceCLI("setup")
	if err != nil || !strings.Contains(out, "wt mcp install claude") || !strings.Contains(out, "wt mcp install codex") ||
		!strings.Contains(out, "wt wing start --local-only") || strings.Contains(out, "Open wt, then a for setup.") {
		t.Fatalf("setup guidance: %q, %v", out, err)
	}
}

func TestDogfoodInstallDryRun(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("WINGTHING_DIR", filepath.Join(t.TempDir(), "absent"))
	for _, provider := range []string{"claude", "codex"} {
		out, err := surfaceCLI("mcp", "install", provider, "--dry-run")
		if err != nil || !strings.Contains(out, "'"+provider+"' 'mcp' 'add'") ||
			!strings.Contains(out, "'mcp' 'stdio' '--client' '"+provider+"'") {
			t.Errorf("%s dry run: %q, %v", provider, out, err)
		}
	}
	if _, err := os.Stat(os.Getenv("WINGTHING_DIR")); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote state: %v", err)
	}
}

func TestDogfoodCoreFlag(t *testing.T) {
	out, err := surfaceCLI("mcp", "stdio", "--help")
	if err != nil || !strings.Contains(out, "--profile") {
		t.Fatalf("stdio profile help: %q, %v", out, err)
	}
	if _, err := surfaceCLI("mcp", "stdio", "--profile", "typo"); err == nil || !strings.Contains(err.Error(), "must be full or core") {
		t.Fatalf("expected profile validation before socket dial: %v", err)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ehrlich-b/wingthing/internal/control"
	"github.com/ehrlich-b/wingthing/internal/controlsocket"
	"github.com/ehrlich-b/wingthing/internal/phonepair"
	"github.com/fsnotify/fsnotify"
)

const dogfoodMCPRequests = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"wingthing_capabilities","arguments":{}}}
`

type dogfoodCLI struct {
	binary, home, state, bin string
}

func dogfoodFixture(t *testing.T) dogfoodCLI {
	t.Helper()
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(os.TempDir(), "d")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	f := dogfoodCLI{localOnlyFixtureBinary(t, repo, root), filepath.Join(root, "home"), filepath.Join(root, "s"), filepath.Join(root, "bin")}
	for _, dir := range []string{f.home, f.state, f.bin} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f dogfoodCLI) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, f.binary, args...)
	cmd.Dir = f.home
	cmd.Env = []string{"HOME=" + f.home, "WINGTHING_DIR=" + f.state,
		"PATH=" + f.bin, "TMPDIR=" + os.TempDir(), "GOMAXPROCS=2"}
	cmd.WaitDelay = time.Second
	return cmd
}

func (f dogfoodCLI) run(t *testing.T, input string, args ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := f.command(ctx, args...)
	cmd.Stdin = strings.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	t.Logf("$ wt %s\nstdout:\n%s\nstderr:\n%s\nexit: %v", strings.Join(args, " "), out, &stderr, err)
	return string(out), stderr.String(), err
}

func (f dogfoodCLI) stop(t *testing.T) {
	t.Helper()
	// Use a fresh context because t.Context has been cancelled at cleanup.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if _, err := os.Stat(filepath.Join(f.state, "wing.pid")); errors.Is(err, os.ErrNotExist) {
		return
	}
	cmd := f.command(ctx, "wing", "stop")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("stop fixture wing: %v: %s", err, out)
	}
}

func dogfoodFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestDogfoodInitConfiguresInstalledAgents(t *testing.T) {
	f := dogfoodFixture(t)
	for _, name := range []string{"claude", "codex", "opencode"} {
		dogfoodFile(t, filepath.Join(f.bin, name), "#!/bin/sh\nexit 1\n", 0700)
	}
	for range 2 {
		out, _, err := f.run(t, "", "init")
		if err != nil || strings.Count(out, "agent found:") != 3 {
			t.Fatalf("init discovery: %v", err)
		}
	}
	list, _, listErr := f.run(t, "", "agent", "list")
	status, _, statusErr := f.run(t, "", "status")
	for _, name := range []string{"claude", "codex", "opencode"} {
		if !strings.Contains(list, "\n"+name+" ") {
			t.Errorf("agent list is missing %s", name)
		}
	}
	if listErr != nil || statusErr != nil || !strings.Contains(status, "agents:  3") {
		t.Fatal("status does not report three configured agents")
	}
}

func TestDogfoodDoctorDefaultFallback(t *testing.T) {
	f := dogfoodFixture(t)
	dogfoodFile(t, filepath.Join(f.state, "config.yaml"), "default_agent: gemini\n", 0600)
	dogfoodFile(t, filepath.Join(f.bin, "codex"), "#!/bin/sh\nprintf codex > selected-agent\n", 0700)
	dogfoodFile(t, filepath.Join(f.bin, "opencode"), "#!/bin/sh\nprintf opencode > selected-agent\n", 0700)
	out, _, err := f.run(t, "", "doctor")
	if err != nil || !strings.Contains(out, "default_agent:    codex (configured gemini is not installed)") {
		t.Error("doctor did not describe the installed fallback or why it was chosen")
	}
	_, _, runErr := f.run(t, "", "run", "--unsandboxed", "fixture prompt")
	selected, markerErr := os.ReadFile(filepath.Join(f.home, "selected-agent"))
	if runErr != nil || markerErr != nil || string(selected) != "codex" {
		t.Errorf("wt run selected %q, want codex: %v / %v", selected, runErr, markerErr)
	}
}

func TestDogfoodDoctorPortableTools(t *testing.T) {
	// The common inventory is used on Darwin. Linux-only tools must be
	// appended by the platform filter instead of living in this inventory.
	for _, cli := range wellKnownCLIs {
		if cli.name == "strace" {
			t.Errorf("Darwin tool inventory includes %s", cli.name)
		}
	}
	f := dogfoodFixture(t)
	out, _, err := f.run(t, "", "doctor")
	if err != nil || strings.Contains(out, "  strace ") != (runtime.GOOS == "linux") {
		t.Fatal("doctor did not filter strace by platform")
	}
}

func TestDogfoodDoctorWingAndRegistrations(t *testing.T) {
	f := dogfoodFixture(t)
	before, _, err := f.run(t, "", "doctor")
	if err != nil {
		t.Fatal(err)
	}
	dogfoodFile(t, filepath.Join(f.home, ".claude.json"), `{"mcpServers":{"personal-wing":{"command":"/bin/wt","args":["mcp","stdio"]}}}`, 0600)
	if err := os.Mkdir(filepath.Join(f.home, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	dogfoodFile(t, filepath.Join(f.home, ".codex", "config.toml"), "[mcp_servers.wingthing]\ncommand = 'wt'\nargs = ['mcp', 'stdio']\n", 0600)
	listener, err := controlsocket.Listen(t.Context(), f.state, "doctor-fixture", func(controlsocket.Hello) (controlsocket.Welcome, controlsocket.Handler, error) {
		return controlsocket.Welcome{}, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	after, _, err := f.run(t, "", "doctor")
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{
		{"Local wing: not running", "Local wing: running"},
		{"Claude Code: not registered", "Claude Code: registered"},
		{"Codex: not registered", "Codex: registered"},
	} {
		if !strings.Contains(before, pair[0]) || !strings.Contains(after, pair[1]) {
			t.Errorf("doctor did not report %q and %q", pair[0], pair[1])
		}
	}
}

func TestDogfoodDoctorUnwritableState(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("requires unprivileged directory access checks")
	}
	for _, existing := range []bool{true, false} {
		name := "existing"
		if !existing {
			name = "missing"
		}
		t.Run(name, func(t *testing.T) {
			f := dogfoodFixture(t)
			locked := f.state
			if !existing {
				f.state = filepath.Join(locked, "missing")
			}
			if err := os.Chmod(locked, 0500); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(locked, 0700)
			out, _, err := f.run(t, "", "doctor")
			if err != nil || !strings.Contains(out, "CLI tools:") || !strings.Contains(out, "API keys:") ||
				!strings.Contains(out, f.state+" is not writable") || !strings.Contains(out, "permission denied") {
				t.Error("doctor did not complete and report the state directory permission problem")
			}
			state, err := os.ReadDir(locked)
			if err != nil || len(state) != 0 {
				t.Errorf("doctor wrote state: %v, %v", state, err)
			}
			if info, err := os.Stat(locked); err != nil || info.Mode().Perm() != 0500 {
				t.Errorf("doctor changed state permissions: %v, %v", info, err)
			}
		})
	}
}

// A wing started by this command has a known mode even if the pairing HTTP
// endpoint cannot answer the follow-up mode query.
func TestDogfoodWingStartKnowsLocalOnlyMode(t *testing.T) {
	t.Run("clean", func(t *testing.T) {
		f := dogfoodFixture(t)
		t.Cleanup(func() { f.stop(t) })
		out, _, err := f.run(t, "", "wing", "start", "--local-only")
		if err != nil || !strings.Contains(out, "relay: disabled") || strings.Contains(out, "unavailable or ambiguous") {
			t.Fatal("clean local-only start did not report its mode")
		}
	})
	f := dogfoodFixture(t)
	t.Cleanup(func() { f.stop(t) })
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if err := watcher.Add(f.state); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(f.state, "phone-control.json")
	disabled := make(chan error, 1)
	go func() {
		for event := range watcher.Events {
			if event.Name != path || !event.Has(fsnotify.Create) {
				continue
			}
			data, err := os.ReadFile(path)
			if err == nil {
				var info phonepair.Control
				if err = json.Unmarshal(data, &info); err == nil {
					info.Token = "unavailable-mode-fixture"
					data, err = json.Marshal(info)
					if err == nil {
						err = os.WriteFile(path, data, 0600)
					}
				}
			}
			disabled <- err
			return
		}
	}()
	out, _, err := f.run(t, "", "wing", "start", "--local-only")
	select {
	case fixtureErr := <-disabled:
		if fixtureErr != nil {
			t.Fatal(fixtureErr)
		}
	default:
		t.Fatal("fixture did not intercept the pairing control publication")
	}
	if err != nil || !strings.Contains(out, "relay: disabled") || !strings.Contains(out, "wt wing start --local-only --listen 0.0.0.0") || strings.Contains(out, "unavailable or ambiguous") {
		t.Fatal("clean local-only start did not use its known mode")
	}
}

func dogfoodCheckMCPResponses(t *testing.T, out string, count int) {
	t.Helper()
	replies := make(map[int]bool)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var reply struct {
			ID     int             `json:"id"`
			Error  json.RawMessage `json:"error"`
			Result struct {
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &reply); err != nil {
			t.Errorf("invalid MCP reply: %v", err)
		} else if reply.Error != nil || reply.Result.IsError || strings.Contains(line, "context canceled") {
			t.Errorf("MCP error: %s", line)
		} else {
			replies[reply.ID] = true
		}
	}
	for id := 1; id <= count; id++ {
		if !replies[id] {
			t.Errorf("missing successful response for request %d", id)
		}
	}
}

func TestDogfoodMCPStdioDrainsOnEOF(t *testing.T) {
	f := dogfoodFixture(t)
	listener, err := controlsocket.Listen(t.Context(), f.state, "mcp-fixture", func(controlsocket.Hello) (controlsocket.Welcome, controlsocket.Handler, error) {
		return controlsocket.Welcome{}, func(ctx context.Context, req control.DirectRequest) control.DirectResponse {
			response := control.DirectResponse{Version: control.ContractVersion, ID: req.ID}
			delay := 80 * time.Millisecond
			if req.Tool == "terminal_wait" {
				var args struct {
					Timeout float64 `json:"timeout_seconds"`
				}
				if err := json.Unmarshal(req.Arguments, &args); err != nil {
					response.Error = err.Error()
					return response
				}
				delay = time.Duration(args.Timeout * float64(time.Second))
			}
			select {
			case <-time.After(delay):
				response.Result = map[string]any{"fixture": req.Tool, "timed_out": req.Tool == "terminal_wait"}
			case <-ctx.Done():
				response.Error = ctx.Err().Error()
			}
			return response
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	input := dogfoodMCPRequests + `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"terminal_wait","arguments":{"session":"fixture","timeout_seconds":0.1}}}` + "\n"
	out, _, err := f.run(t, input, "mcp", "stdio")
	if err != nil {
		t.Fatal(err)
	}
	dogfoodCheckMCPResponses(t, out, 4)
	if !strings.Contains(out, `"timed_out":true`) {
		t.Error("terminal_wait did not return its own timeout result")
	}
}

func TestDogfoodMCPStdioAutoStartsLocalWing(t *testing.T) {
	f := dogfoodFixture(t)
	t.Cleanup(func() { f.stop(t) })
	_, stderr, err := f.run(t, dogfoodMCPRequests, "mcp", "stdio", "--no-autostart")
	if err == nil || !strings.Contains(stderr, "no local wing") {
		t.Error("--no-autostart did not report a missing local wing")
	}
	if _, err := os.Stat(filepath.Join(f.state, "wing.pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("--no-autostart started a daemon")
	}
	out, stderr, err := f.run(t, dogfoodMCPRequests, "mcp", "stdio", "--client", "codex")
	if err != nil || !strings.Contains(stderr, "Started a local-only wing") {
		t.Fatalf("MCP did not report a local-only autostart: %v", err)
	}
	dogfoodCheckMCPResponses(t, out, 3)
	args, err := os.ReadFile(filepath.Join(f.state, "wing.args"))
	if err != nil || !strings.Contains(string(args), "--local-only") {
		t.Fatalf("autostart arguments = %q: %v", args, err)
	}
}

func TestDogfoodMCPDialDistinguishesSocketFailures(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("requires unprivileged Unix socket permissions")
	}
	f := dogfoodFixture(t)
	path, err := controlsocket.Path(f.state)
	if err != nil {
		// The relocated runtime directory may not exist before the first
		// listen; Path still returns the derived endpoint.
		t.Log(err)
	}
	check := func(errno error, text string) {
		t.Helper()
		_, err := controlsocket.Dial(t.Context(), f.state, controlsocket.Hello{})
		t.Logf("dial control.sock (%v): %v", errno, err)
		if !errors.Is(err, errno) || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), text) {
			t.Errorf("expected %v and %q at %s, got %v", errno, text, path, err)
		}
	}
	check(syscall.ENOENT, "no local wing")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	listener.SetUnlinkOnClose(false)
	defer listener.Close()
	if err := os.Chmod(path, 0000); err != nil {
		t.Fatal(err)
	}
	check(syscall.EACCES, "blocked by permissions or a sandbox")
	_, stderr, err := f.run(t, "", "mcp", "stdio")
	if err == nil || !strings.Contains(stderr, path) || !strings.Contains(stderr, "blocked by permissions or a sandbox") {
		t.Error("MCP stdio hid the socket permission failure")
	}
	if _, err := os.Stat(filepath.Join(f.state, "wing.pid")); !errors.Is(err, os.ErrNotExist) {
		t.Error("MCP stdio attempted startup after a permission failure")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	check(syscall.ECONNREFUSED, "no local wing")
}

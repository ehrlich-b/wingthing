//go:build linux || darwin

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/creack/pty"
	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/fsnotify/fsnotify"
)

// A real interactive provider process, with a durable input journal. The fence
// acknowledges all preceding input, so duplicate delivery needs no quiet period.
const upgradeProvider = `import json, os, sys, tty
if '--version' in sys.argv:
 print('2.1.285 (Claude Code)'); sys.exit(0)
if '--help' in sys.argv:
 print('--settings --session-id --permission-mode'); sys.exit(0)
tty.setraw(0)
with open('provider.pid','w') as f: f.write(str(os.getpid()))
os.write(1,b'UPGRADE_MARKER\r\n')
buffer=b''
while True:
 chunk=os.read(0,1)
 if not chunk: break
 if chunk not in (b'\r',b'\n'): buffer+=chunk; continue
 line=buffer.decode(); buffer=b''
 with open('inputs.jsonl','a') as f: f.write(json.dumps(line)+'\n'); f.flush(); os.fsync(f.fileno())
 os.write(1,('ACK:'+line+'\r\n').encode())
`

type upgradeOutput struct {
	mu      sync.Mutex
	data    bytes.Buffer
	changed chan struct{}
}

func newUpgradeOutput() *upgradeOutput { return &upgradeOutput{changed: make(chan struct{})} }
func (o *upgradeOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, e := o.data.Write(p)
	close(o.changed)
	o.changed = make(chan struct{})
	return n, e
}
func (o *upgradeOutput) text() string { o.mu.Lock(); defer o.mu.Unlock(); return o.data.String() }

type upgradeProcess struct {
	cmd    *exec.Cmd
	output *upgradeOutput
	done   chan struct{}
	err    error
}

func upgradeStart(t *testing.T, env []string, dir, binary string, args ...string) (*upgradeProcess, io.WriteCloser) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Env = env
	cmd.Dir = dir
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &upgradeProcess{cmd: cmd, output: newUpgradeOutput(), done: make(chan struct{})}
	cmd.Stdout = p.output
	cmd.Stderr = p.output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("child %v output:\n%s", cmd.Args, p.output.text())
		}
		_ = input.Close()
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Kill()
			<-p.done
		}
	})
	return p, input
}
func (p *upgradeProcess) contains(t *testing.T, want string) string {
	t.Helper()
	for {
		p.output.mu.Lock()
		text := p.output.data.String()
		changed := p.output.changed
		p.output.mu.Unlock()
		if strings.Contains(text, want) {
			return text
		}
		select {
		case <-changed:
		case <-p.done:
			t.Fatalf("process exited waiting for %q: %v\n%s", want, p.err, p.output.text())
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
}
func (p *upgradeProcess) wait(t *testing.T) string {
	t.Helper()
	select {
	case <-p.done:
		if p.err != nil {
			t.Fatalf("process: %v\n%s", p.err, p.output.text())
		}
		return p.output.text()
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
		return ""
	}
}
func upgradeRun(t *testing.T, env []string, dir, binary string, args ...string) string {
	t.Helper()
	p, in := upgradeStart(t, env, dir, binary, args...)
	_ = in.Close()
	return p.wait(t)
}
func upgradeCopy(t *testing.T, source, target string) {
	t.Helper()
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, data, 0700); err != nil {
		t.Fatal(err)
	}
}
func upgradeBuild(t *testing.T, dir, version string) string {
	t.Helper()
	binary := filepath.Join(dir, "wt-"+version)
	build := exec.CommandContext(t.Context(), "nice", "-n", "10", "go", "build", "-p", "2", "-buildvcs=false", "-ldflags", "-X main.version="+version, "-o", binary, "./cmd/wt")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	return binary
}
func upgradeEvidence(t *testing.T, name string, data any) {
	t.Helper()
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %s", name, encoded)
	if dir := os.Getenv("WT_UPGRADE_EVIDENCE"); dir != "" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), append(encoded, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUpgradeLiveSessions(t *testing.T) {
	source := os.Getenv("WT_UPGRADE_BASELINE_BINARY")
	if source == "" {
		t.Skip("set WT_UPGRADE_BASELINE_BINARY to a released v0.149.5 binary")
	}
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(repo, ".scratch")
	if configured := os.Getenv("WT_FIXTURE_SCRATCH"); configured != "" {
		scratch = configured
	}
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(scratch, "u-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	home := filepath.Join(root, "h")
	state := filepath.Join(root, "s")
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{home, state, bin} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Copy the installed historical binary before inspecting or running it.
	old := filepath.Join(bin, "wt-old")
	upgradeCopy(t, source, old)
	environment := []string{"HOME=" + home, "WINGTHING_DIR=" + state, "PATH=" + bin + ":/usr/bin:/bin", "TERM=xterm-256color", "SHELL=/bin/sh", "PYTHONDONTWRITEBYTECODE=1"}
	oldVersion := strings.TrimSpace(upgradeRun(t, environment, root, old, "--version"))
	upgradeEvidence(t, "baseline.json", map[string]any{"version": oldVersion, "sha256": upgradeSHA(t, old)})
	if oldVersion != "wt version v0.149.5" {
		t.Fatalf("installed baseline: %s; require v0.149.5", oldVersion)
	}
	candidate := upgradeBuild(t, bin, "v0.150.0")
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!"+python+"\n"+upgradeProvider), 0700); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveWingConfig(state, &config.WingConfig{AllowUnsandboxed: true}); err != nil {
		t.Fatal(err)
	}
	startWing := func(binary string) *upgradeProcess {
		p, _ := upgradeStart(t, environment, root, binary, "wing", "start", "--local-only", "--foreground", "--paths", root)
		p.contains(t, "wing: local control ready")
		return p
	}
	wing := startWing(old)
	// Use the old CLI's MCP transport for admission, rather than manufacturing
	// metadata or substituting a fake egg server.
	sessions := []map[string]any{}
	ids := []string{}
	t.Cleanup(func() {
		for _, id := range ids {
			cmd := exec.Command(candidate, "session", "kill", id)
			cmd.Env = environment
			_ = cmd.Run()
		}
	})
	for i, name := range []string{"upgradeone", "upgradetwo", "upgradethree"} {
		work := filepath.Join(root, strconv.Itoa(i))
		if err := os.Mkdir(work, 0700); err != nil {
			t.Fatal(err)
		}
		result := upgradeMCP(t, environment, work, old, "agent_start", map[string]any{"agent": "claude", "cwd": work, "label": name})
		id, ok := result["session"].(string)
		if !ok || id == "" {
			t.Fatalf("admission: %v", result)
		}
		ids = append(ids, id)
		attached, input := upgradeStart(t, environment, work, old, "attach", id)
		attached.contains(t, "UPGRADE_MARKER")
		_, _ = io.WriteString(input, "\x02q")
		attached.wait(t)
		eggDir := filepath.Join(state, "eggs", id)
		eggPID := upgradePID(t, filepath.Join(eggDir, "egg.pid"))
		providerPID := upgradePID(t, filepath.Join(work, "provider.pid"))
		sessions = append(sessions, map[string]any{"id": id, "name": name, "work": work, "egg_pid": eggPID, "provider_pid": providerPID})
	}
	if err := wing.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	upgradeStopWing(t, wing)
	wing = startWing(candidate)
	// Bare wt must enumerate the surviving sessions in a real terminal.
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	if err := pty.Setsize(master, &pty.Winsize{Cols: 120, Rows: 30}); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), candidate)
	cmd.Env = environment
	cmd.Dir = root
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	dashboard := &upgradeProcess{cmd: cmd, output: newUpgradeOutput(), done: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	readDone := make(chan struct{})
	go func() { _, _ = io.Copy(dashboard.output, master); close(readDone) }()
	go func() { dashboard.err = cmd.Wait(); close(dashboard.done) }()
	t.Cleanup(func() {
		select {
		case <-dashboard.done:
		default:
			_ = cmd.Process.Kill()
			<-dashboard.done
		}
		_ = master.Close()
		<-readDone
	})
	for _, s := range sessions {
		dashboard.contains(t, s["name"].(string))
	}
	_, _ = io.WriteString(master, "q")
	dashboard.wait(t)
	// A compatible old client returns a versioned capability response. It must
	// not wait forever merely because the executable version changed.
	capabilities := upgradeMCP(t, environment, root, old, "wingthing_capabilities", map[string]any{})
	if capabilities["version"] != "v0.150.0" {
		t.Fatalf("old client did not report candidate version: %v", capabilities)
	}
	for _, s := range sessions {
		id := s["id"].(string)
		work := s["work"].(string)
		attached, input := upgradeStart(t, environment, work, candidate, "attach", id)
		attached.contains(t, "UPGRADE_MARKER")
		_, _ = io.WriteString(input, "typed-once\rfence\r")
		attached.contains(t, "ACK:fence")
		_, _ = io.WriteString(input, "\x02q")
		attached.wait(t)
		journal, err := os.ReadFile(filepath.Join(work, "inputs.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if string(journal) != "\"typed-once\"\n\"fence\"\n" {
			t.Fatalf("input duplicated or lost: %s", journal)
		}
		watcher, err := fsnotify.NewWatcher()
		if err != nil {
			t.Fatal(err)
		}
		eggDir := filepath.Join(state, "eggs", id)
		if err := watcher.Add(eggDir); err != nil {
			t.Fatal(err)
		}
		waitEgg := upgradeWatchExit(t, s["egg_pid"].(int))
		waitProvider := upgradeWatchExit(t, s["provider_pid"].(int))
		upgradeRun(t, environment, work, candidate, "session", "kill", id)
		waitProvider()
		waitEgg()
		for {
			if _, err := os.Stat(filepath.Join(eggDir, "egg.pid")); os.IsNotExist(err) {
				break
			}
			select {
			case <-watcher.Events:
			case err := <-watcher.Errors:
				t.Fatal(err)
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			}
		}
		_ = watcher.Close()
		s["marker_attached"] = true
		s["inputs"] = strings.Split(strings.TrimSpace(string(journal)), "\n")
		s["no_survivors"] = true
		delete(s, "work")
	}
	if err := wing.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	upgradeStopWing(t, wing)
	upgradeEvidence(t, "upgrade.json", map[string]any{"baseline": oldVersion, "candidate": "v0.150.0", "candidate_sha256": upgradeSHA(t, candidate), "baseline_sha256": upgradeSHA(t, old), "bare_wt_lists_all": true, "old_client_version_message": capabilities["version"], "sessions": sessions})
}

// Historical foreground wings report context cancellation as exit status 1
// after a clean interrupt; that is distinct from a startup or runtime failure.
func upgradeStopWing(t *testing.T, p *upgradeProcess) {
	t.Helper()
	select {
	case <-p.done:
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	}
	if p.err != nil && (!strings.Contains(p.output.text(), "wing daemon exiting cleanly") || !strings.HasSuffix(strings.TrimSpace(p.output.text()), "Error: context canceled")) {
		t.Fatalf("wing stop: %v\n%s", p.err, p.output.text())
	}
}

func upgradeMCP(t *testing.T, env []string, dir, binary, tool string, args any) map[string]any {
	t.Helper()
	p, input := upgradeStart(t, env, dir, binary, "mcp", "stdio", "--unsandboxed")
	request := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}}
	if err := json.NewEncoder(input).Encode(request); err != nil {
		t.Fatal(err)
	}
	p.contains(t, "}\n")
	_ = input.Close()
	output := p.wait(t)
	var response struct {
		Result struct {
			Data    map[string]any `json:"structuredContent"`
			IsError bool           `json:"isError"`
		} `json:"result"`
		Error any `json:"error"`
	}
	// MCP logs stay on stderr; find the JSON response among diagnostics.
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "{") {
			if err := json.Unmarshal([]byte(line), &response); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if response.Error != nil || response.Result.IsError || response.Result.Data == nil {
		t.Fatalf("old MCP %s: %s", tool, output)
	}
	return response.Result.Data
}
func upgradePID(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}
func upgradeSHA(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func TestUpgradeReplaceFromFixtureFeed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux builds trust the fixture feed through SSL_CERT_FILE")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("builds two versions and needs the Go toolchain")
	}
	root := t.TempDir()
	before := upgradeBuild(t, root, "v0.150.0")
	after := upgradeBuild(t, root, "v0.150.1")
	installed := filepath.Join(root, "wt")
	upgradeCopy(t, before, installed)
	artifact, err := os.ReadFile(after)
	if err != nil {
		t.Fatal(err)
	}
	asset := fmt.Sprintf("wt-%s-%s", runtime.GOOS, runtime.GOARCH)
	requests := newUpgradeOutput()
	feed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(requests, r.URL.Path)
		switch r.URL.Path {
		case "/dl/latest.json":
			_, _ = io.WriteString(w, `{"tag_name":"v0.150.1"}`)
		case "/dl/v0.150.1/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(artifact), asset)
		case "/dl/v0.150.1/" + asset:
			_, _ = w.Write(artifact)
		default:
			http.Error(w, "unexpected fixture request", http.StatusNotFound)
		}
	}))
	defer feed.Close()
	cert := filepath.Join(root, "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: feed.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + root, "WINGTHING_DIR=" + filepath.Join(root, "s"), "PATH=/usr/bin:/bin", "WT_DOWNLOAD_BASE=" + feed.URL + "/dl", "SSL_CERT_FILE=" + cert}
	output := upgradeRun(t, env, root, installed, "update")
	if !strings.Contains(output, "updated to v0.150.1") {
		t.Fatal(output)
	}
	if got := upgradeRun(t, env, root, installed, "--version"); strings.TrimSpace(got) != "wt version v0.150.1" {
		t.Fatal(got)
	}
	if upgradeSHA(t, installed) != upgradeSHA(t, after) {
		t.Fatal("installed bytes do not match verified artifact")
	}
	wantRequests := "/dl/latest.json\n/dl/v0.150.1/SHA256SUMS\n/dl/v0.150.1/" + asset + "\n"
	if requests.text() != wantRequests {
		t.Fatalf("feed requests: %s", requests.text())
	}
	upgradeEvidence(t, "replace.json", map[string]any{"output": output, "requests": strings.Split(strings.TrimSpace(requests.text()), "\n"), "installed_sha256": upgradeSHA(t, installed), "version": "v0.150.1"})
}

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/wingthing/internal/auth"
	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/control"
	"github.com/ehrlich-b/wingthing/internal/eggclient"
	"github.com/ehrlich-b/wingthing/internal/localmcp"
	"github.com/ehrlich-b/wingthing/internal/localrelay"
	"github.com/ehrlich-b/wingthing/internal/relay"
	"github.com/ehrlich-b/wingthing/internal/sessionrole"
	"github.com/ehrlich-b/wingthing/internal/sshcontrol"
	"github.com/ehrlich-b/wingthing/internal/testprovider"
	"github.com/ehrlich-b/wingthing/internal/testssh"
	"github.com/fsnotify/fsnotify"
)

// TestEverywhereWalk measures the current default app, including known gaps.
// A recorded journey failure is a score, not permission to change the product.
// Infrastructure/protocol failures still fail the test. Explicit selection keeps
// an ordinary package unit run independent of a browser installation.
func TestEverywhereWalk(t *testing.T) {
	if os.Getenv("WT_EVERYWHERE_WALK") != "1" {
		t.Skip("set WT_EVERYWHERE_WALK=1 to measure the built app with Chromium")
	}
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ssh := testssh.New(t)
	binary := localOnlyFixtureBinary(t, repo, ssh.Root)
	// Check the physical checklist's CLI forms without starting its gateway or
	// reading any real paired devices. Keep the native help as syntax evidence.
	cliHelp := make(map[string]string)
	for _, args := range [][]string{{"devices"}, {"phone", "serve"}} {
		command := "wt " + strings.Join(args, " ")
		probe := exec.CommandContext(t.Context(), binary, append(args, "--help")...)
		probe.Env = []string{"HOME=" + ssh.Root, "WINGTHING_DIR=" + filepath.Join(ssh.Root, "help-state"), "PATH=" + os.Getenv("PATH")}
		output, err := probe.CombinedOutput()
		if err != nil || !strings.Contains(string(output), command+" [") {
			t.Fatalf("physical checklist CLI %s: %v\n%s", command, err, output)
		}
		cliHelp[command] = string(output)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, text string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(ssh.Root, "claude"), "#!"+python+"\n"+testprovider.EverywhereClaude, 0700)
	scratch := filepath.Join(repo, ".scratch")
	if configured := os.Getenv("WT_FIXTURE_SCRATCH"); configured != "" {
		scratch = configured
	}
	states := []string{testprovider.ShortStateDir(t, scratch), testprovider.ShortStateDir(t, scratch)}
	homes := []string{filepath.Join(ssh.Root, "mac"), filepath.Join(ssh.Root, "desktop")}
	for i := range states {
		if err := os.Mkdir(homes[i], 0700); err != nil {
			t.Fatal(err)
		}
		// This trusted fake is the outer fixture boundary, as in the other built
		// provider tests. No ambient account state or credentials are inherited.
		write(filepath.Join(states[i], "egg.yaml"), "isolation: privileged\n", 0600)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	base := "http://" + address
	evidence := os.Getenv("WT_EVERYWHERE_EVIDENCE")
	if evidence == "" {
		evidence = t.TempDir()
	}
	if err := os.MkdirAll(evidence, 0700); err != nil {
		t.Fatal(err)
	}
	start := func(i int, label string, args ...string) {
		t.Helper()
		if err := config.SaveWingConfig(states[i], &config.WingConfig{Label: label, PhoneFleet: true, AllowUnsandboxed: true, Roost: base}); err != nil {
			t.Fatal(err)
		}
		process := exec.Command(binary, args...)
		process.Env = []string{"HOME=" + homes[i], "WINGTHING_DIR=" + states[i], "PATH=" + ssh.Root + string(os.PathListSeparator) + os.Getenv("PATH"), "WT_FAKE_SSH_ROOT=" + ssh.Root, "SHELL=/bin/sh", "TERM=xterm-256color", "PYTHONDONTWRITEBYTECODE=1", "GOMAXPROCS=2"}
		process.Dir = homes[i]
		logPath := filepath.Join(evidence, fmt.Sprintf("wing-%d.log", i))
		logFile, err := os.Create(logPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = logFile.Close() })
		process.Stdout = logFile
		ready, done := make(chan struct{}), make(chan error, 1)
		readyErrors := make(chan error, 1)
		var readyReader, readyWriter *os.File
		if i == 0 {
			readyReader, readyWriter, err = os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = readyReader.Close(); _ = readyWriter.Close() })
			process.ExtraFiles = []*os.File{readyWriter}
			process.Env = append(process.Env, localrelay.RoostReadyFDEnv+"=3")
		}
		logs, err := process.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			_ = readyWriter.Close()
			go func() {
				message, err := bufio.NewReader(readyReader).ReadString('\n')
				if err != nil || message != "ready\n" {
					readyErrors <- fmt.Errorf("roost readiness event %q: %v", message, err)
					return
				}
				close(ready)
			}()
		}
		go func() {
			var diagnostics strings.Builder
			announced := false
			scanner := bufio.NewScanner(logs)
			for scanner.Scan() {
				diagnostics.WriteString(scanner.Text() + "\n")
				_, _ = fmt.Fprintln(logFile, scanner.Text())
				if i != 0 && !announced && strings.Contains(scanner.Text(), "wing: local control ready") {
					announced = true
					close(ready)
				}
			}
			err := process.Wait()
			if err != nil {
				err = fmt.Errorf("%w: %s", err, diagnostics.String())
			}
			done <- err
		}()
		t.Cleanup(func() {
			_ = process.Process.Signal(os.Interrupt)
			<-done
			if t.Failed() {
				data, _ := os.ReadFile(logPath)
				t.Logf("wing %d diagnostics:\n%s", i, data)
			}
		})
		select {
		case <-ready:
		case err := <-readyErrors:
			t.Fatal(err)
		case err := <-done:
			done <- err
			t.Fatalf("wing startup: %v", err)
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
	start(0, "Mac fixture", "roost", "start", "--foreground", "--addr", address)
	db, err := relay.OpenRelay(filepath.Join(states[0], "roost.db"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := auth.GenerateAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateDeviceToken(token, "local", "everywhere-fixture", nil); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if err := auth.NewTokenStore(states[1]).Save(&auth.DeviceToken{Token: token, UserID: "local", DeviceID: "everywhere-fixture"}); err != nil {
		t.Fatal(err)
	}
	if _, err := config.BindLocalOwnerRelay(states[1], base, "local"); err != nil {
		t.Fatal(err)
	}
	start(1, "Desktop fixture", "wing", "start", "--foreground", "--roost", base)
	metas := make([]sshcontrol.Metadata, 2)
	for i := range metas {
		metas[i], err = sshcontrol.InspectLocal(t.Context(), states[i], "")
		if err != nil {
			t.Fatal(err)
		}
	}
	ssh.Host(t, "walk-peer", metas[1])
	if err := config.SaveRemotes(states[0], map[string]config.Remote{"walk-peer": {SSHTarget: "walk-peer", WTBinary: binary, WingID: metas[1].WingID, WingthingDir: states[1], ControlSocket: metas[1].ControlSocket, ControlVersion: control.ContractVersion}}); err != nil {
		t.Fatal(err)
	}
	call := func(state, name string, args any) map[string]any {
		t.Helper()
		wire, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		value, err := localmcp.CallLocalWingTool(t.Context(), state, "", name, wire)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return value
	}
	ids := make([]string, 2)
	for i := range states {
		// Install the watch before the fake can publish readiness. No sleeps or
		// elapsed-time loops decide whether native startup completed.
		watcher, err := fsnotify.NewWatcher()
		if err != nil {
			t.Fatal(err)
		}
		defer watcher.Close()
		if err := watcher.Add(homes[i]); err != nil {
			t.Fatal(err)
		}
		result := call(states[i], "agent_start", map[string]any{"agent": "claude", "cwd": homes[i], "model": "fixture", "label": []string{"wing", "Remote-DNS-investigation-with-a-long-descriptive-session-name"}[i]})
		ids[i], _ = result["session"].(string)
		if ids[i] == "" {
			t.Fatalf("missing launched identity: %v", result)
		}
		state, id := states[i], ids[i]
		t.Cleanup(func() { _ = eggclient.KillOrphanEggContext(context.Background(), &config.Config{Dir: state}, id) })
		for {
			if _, err := os.Stat(filepath.Join(homes[i], ".everywhere-ready")); err == nil {
				break
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			select {
			case <-watcher.Events:
			case err := <-watcher.Errors:
				t.Fatal(err)
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			}
		}
	}
	if err := sessionrole.Write(filepath.Join(states[0], "eggs", ids[0]), sessionrole.Metadata{Pinned: true, Role: "coordinator"}); err != nil {
		t.Fatal(err)
	}
	localWorker := call(states[0], "terminal_start", map[string]any{"cwd": homes[0], "command": []string{"/bin/cat"}})
	workerID, _ := localWorker["session"].(string)
	if workerID == "" {
		t.Fatalf("missing local worker identity: %v", localWorker)
	}
	t.Cleanup(func() {
		_ = eggclient.KillOrphanEggContext(context.Background(), &config.Config{Dir: states[0]}, workerID)
	})
	if err := eggclient.WriteSessionName(filepath.Join(states[0], "eggs", workerID), "Local-release-compatibility-investigation"); err != nil {
		t.Fatal(err)
	}
	// Archived sessions make the visible inventory realistic, with overlapping
	// IDs on separate machines and no transcript search term in row metadata.
	for i, state := range states {
		owner, err := config.EnsureLocalOwner(state, "")
		if err != nil {
			t.Fatal(err)
		}
		for n := range 5 {
			dir := filepath.Join(state, "eggs", fmt.Sprintf("archive-%d", n))
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := eggclient.WriteEggOwner(dir, owner.ID, ""); err != nil {
				t.Fatal(err)
			}
			if err := eggclient.WriteSessionName(dir, fmt.Sprintf("Machine-%d-release-compatibility-investigation-number-%d", i, n)); err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(dir, "egg.meta"), "agent=claude\ncwd="+homes[i]+"\nprovider_home="+homes[i]+"\n", 0600)
			write(filepath.Join(dir, "lifecycle.jsonl"), "{\"sequence\":1,\"type\":\"message\",\"role\":\"assistant\",\"text\":\"Release checks are archived.\"}\n", 0600)
		}
	}
	started := time.Now()
	inventory := call(states[0], "session_inventory", map[string]any{"include_remotes": true})
	rows, _ := inventory["sessions"].([]any)
	if len(rows) != 13 || inventory["complete"] != true {
		t.Fatalf("two-machine SSH inventory: %v", inventory)
	}
	read := call(states[0], "session_action", map[string]any{"origin_wing_id": metas[1].WingID, "session_id": ids[1], "operation": "session_read"})
	wire, _ := json.Marshal(read)
	if !strings.Contains(string(wire), "transcript-needle-orchid") || !strings.Contains(string(wire), `"kind":"via"`) {
		t.Fatalf("qualified SSH transcript: %s", wire)
	}
	search := call(states[0], "session_search", map[string]any{"query": "transcript-needle-orchid", "include_remotes": true})
	matches, _ := search["sessions"].([]any)
	if len(matches) != 2 || search["complete"] != true {
		t.Fatalf("backend transcript search: %v", search)
	}
	t.Logf("step 3 PASS: two-machine inventory and qualified SSH transcript in %.3f ms", float64(time.Since(started).Microseconds())/1000)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), node, filepath.Join(repo, "web/test/everywhere-walk-browser.mjs"), base, metas[0].WingID, metas[1].WingID, ids[0], ids[1])
	cmd.Dir = repo
	output, err := cmd.CombinedOutput()
	fmt.Print(string(output))
	if err != nil {
		t.Fatalf("everywhere browser measurement: %v", err)
	}
	// Native reads independently prove the browser's messages reached the right
	// provider, rather than trusting optimistic text in the browser alone.
	native := make([]map[string]any, 2)
	for i, phrase := range []string{"Coordinator check", "Remote steering check"} {
		view := call(states[i], "session_read", map[string]any{"session": ids[i]})
		wire, _ := json.Marshal(view)
		if !strings.Contains(string(wire), "Everywhere reply: "+phrase) {
			t.Fatalf("native message receipt missing on machine %d: %s", i, wire)
		}
		if i == 1 && !strings.Contains(string(wire), "Everywhere reply: Terminal takeover check") {
			t.Fatalf("native terminal input receipt missing: %s", wire)
		}
		native[i] = view
	}
	if output := os.Getenv("WT_EVERYWHERE_EVIDENCE"); output != "" {
		wire, err := json.MarshalIndent(map[string]any{"inventory": inventory, "qualified_ssh_read": read, "backend_transcript_search": search, "native_message_receipts": native, "physical_check_cli_help": cliHelp}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(output, "native.json"), string(wire)+"\n", 0600)
	}
}

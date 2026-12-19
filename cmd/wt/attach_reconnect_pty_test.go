package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/eggclient"
	"github.com/ehrlich-b/wingthing/internal/sshcontrol"
	"github.com/ehrlich-b/wingthing/internal/testsocket"
	"github.com/ehrlich-b/wingthing/internal/testssh"
)

func TestBuiltWTBareAttachReconnectPTY(t *testing.T) {
	binary := fidelityBuild(t)
	t.Run("verified", func(t *testing.T) { testBareAttachReconnectPTY(t, binary, true) })
	t.Run("framed", func(t *testing.T) { testBareAttachReconnectPTY(t, binary, false) })
}

func testBareAttachReconnectPTY(t *testing.T, binary string, verified bool) {
	t.Helper()
	f := reconnectPTYEgg(t, binary)
	startReconnectPTYWing(t, binary, f)
	ssh := testssh.New(t)
	meta, err := sshcontrol.InspectLocal(t.Context(), f.home, "")
	if err != nil {
		t.Fatal(err)
	}
	ssh.Host(t, "reconnect-peer", meta)
	state := testsocket.Dir(t)
	profile := config.Remote{SSHTarget: "reconnect-peer", WTBinary: binary, WingthingDir: meta.WingthingDir}
	if verified {
		profile.WingID, profile.ControlSocket, profile.ControlVersion = meta.WingID, meta.ControlSocket, meta.Version
	}
	if err := config.SaveRemotes(state, map[string]config.Remote{"fixture": profile}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary)
	cmd.Dir = state
	cmd.Env = append(append([]string{}, f.cmd.Env...), "HOME="+state, "WINGTHING_DIR="+state, "PATH="+ssh.Root+":/usr/bin:/bin", "WT_FAKE_SSH_ROOT="+ssh.Root, "WT_FAKE_SSH_EXECUTE=1")
	initial := reconnectPTYModes()
	h := startFidelityTerminal(t, cmd, initial)
	waitReconnectPTY(h, "reconnect fixture", 0)
	waitReconnectPTY(h, "Enter open", 0)
	h.send("\r")
	pid := primeReconnectPTY(t, f, h)
	nextTransport := func() *testssh.Forward {
		select {
		case forward := <-ssh.Started:
			return forward
		case <-time.After(5 * time.Second):
			t.Fatalf("SSH fixture did not report attachment transport: %q", h.snapshot())
			return nil
		}
	}
	first := nextTransport()
	before := len(h.snapshot())
	ssh.Offline(t, first.Host, true)
	if err := (&os.Process{Pid: first.PID}).Kill(); err != nil {
		t.Fatal(err)
	}
	t.Logf("bare wt attached session fidelity to provider %s and killed SSH process %d", pid, first.PID)
	waitReconnectPTY(h, "connection lost; reconnecting", before)
	h.send("x")
	waitReconnectPTY(h, "offline input dropped", before)
	ssh.Offline(t, first.Host, false)
	second := nextTransport()
	if second.PID == first.PID {
		t.Fatal("SSH transport PID did not change")
	}
	if verified != (second.Socket != "") {
		t.Fatalf("reconnect changed the selected SSH route: %+v", second)
	}
	checkReconnectPTY(t, h, pid, before)
	after := len(h.snapshot())
	h.send("\x02q")
	waitReconnectPTY(h, "Enter open", after)
	h.send("q")
	waitReconnectPTYExit(t, h)
	h.assertCleanup(initial, false)
	t.Logf("session fidelity retained provider %s via SSH %d, dropped offline input, and restored terminal modes on detach", pid, second.PID)
}

func TestBuiltWTWingAttachReconnectPTY(t *testing.T) {
	binary := fidelityBuild(t)
	f := reconnectPTYEgg(t, binary)
	stop := startReconnectPTYWing(t, binary, f)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "attach", "reconnect-fixture")
	cmd.Env = f.cmd.Env
	initial := reconnectPTYModes()
	h := startFidelityTerminal(t, cmd, initial)
	pid := primeReconnectPTY(t, f, h)
	before := len(h.snapshot())
	stop()
	t.Logf("stopped the wing while session fidelity was attached to provider %s", pid)
	waitReconnectPTY(h, "connection lost; reconnecting", before)
	h.send("x")
	waitReconnectPTY(h, "offline input dropped", before)
	if err := eggclient.WriteSessionName(filepath.Dir(f.socket), "renamed-fixture"); err != nil {
		t.Fatal(err)
	}
	startReconnectPTYWing(t, binary, f)
	checkReconnectPTY(t, h, pid, before)
	h.send("\x02q")
	waitReconnectPTY(h, "[detached from reconnect-fixture]", before)
	waitReconnectPTYExit(t, h)
	h.assertCleanup(initial, false)
	t.Logf("restarted the wing and reattached session fidelity to provider %s; offline input was dropped and terminal modes restored", pid)
}

func reconnectPTYEgg(t *testing.T, binary string) *fidelityEgg {
	t.Helper()
	provider := filepath.Join(t.TempDir(), "provider.py")
	if err := os.WriteFile(provider, []byte(`import os, tty
tty.setraw(0)
pid = str(os.getpid())
os.write(1, ('ATTACH_READY:' + pid + '\r\n').encode())
while True:
    c = os.read(0, 1)
    if c == b'a': os.write(1, ('\x1b[?1000h\x1b[?1006h\x1b[?2004h\x1b[?25lBEFORE_DROP:' + pid + '\r\n').encode())
    elif c == b'b': os.write(1, ('AFTER_RECONNECT:' + pid + '\r\n').encode())
    elif c == b'x': os.write(1, b'OFFLINE_INPUT_REPLAYED\r\n')
    elif not c: break
`), 0600); err != nil {
		t.Fatal(err)
	}
	f := startFidelityEgg(t, binary, provider)
	if err := eggclient.WriteSessionName(filepath.Dir(f.socket), "reconnect-fixture"); err != nil {
		t.Fatal(err)
	}
	return f
}

func startReconnectPTYWing(t *testing.T, binary string, f *fidelityEgg) func() {
	t.Helper()
	p, ready := startSliceCProcess(t, binary, []string{"wing", "start", "--local-only", "--foreground", "--paths", f.home}, f.cmd.Env, f.home, "wing: local control ready", nil)
	stopped := false
	stop := func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		_ = p.cmd.Process.Signal(os.Interrupt)
		select {
		case err := <-p.done:
			if err != nil && !strings.Contains(p.diagnostics(), "wing daemon exiting cleanly") {
				t.Errorf("wing shutdown: %v\n%s", err, p.diagnostics())
			}
		case <-time.After(5 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
			t.Error("wing shutdown timed out")
		}
	}
	t.Cleanup(stop)
	select {
	case <-ready:
	case err := <-p.done:
		stopped = true
		t.Fatalf("wing startup: %v\n%s", err, p.diagnostics())
	case <-time.After(5 * time.Second):
		t.Fatalf("wing startup timed out: %s", p.diagnostics())
	}
	return stop
}

func reconnectPTYModes() map[int]bool {
	return map[int]bool{25: true, 1000: false, 1002: false, 1006: false, 2004: false}
}

func primeReconnectPTY(t *testing.T, f *fidelityEgg, h *fidelityTerminal) string {
	t.Helper()
	const marker = "ATTACH_READY:"
	waitReconnectPTY(h, marker, 0)
	start := bytes.Index(h.snapshot(), []byte(marker)) + len(marker)
	waitReconnectPTY(h, "\n", start)
	tail := h.snapshot()[start:]
	pid := string(bytes.TrimSpace(bytes.SplitN(tail, []byte("\n"), 2)[0]))
	if n, err := strconv.Atoi(pid); err != nil || n <= 0 {
		t.Fatalf("invalid provider PID %q: %q\negg: %s", pid, h.snapshot(), f.logs.bytes())
	}
	h.send("a")
	waitReconnectPTY(h, "BEFORE_DROP:"+pid, 0)
	return pid
}

func checkReconnectPTY(t *testing.T, h *fidelityTerminal, pid string, before int) {
	t.Helper()
	waitReconnectPTY(h, "BEFORE_DROP:"+pid, before)
	h.send("b")
	waitReconnectPTY(h, "AFTER_RECONNECT:"+pid, before)
	h.assertModes(map[int]bool{25: false, 1000: true, 1006: true, 2004: true})
	if bytes.Contains(h.snapshot(), []byte("OFFLINE_INPUT_REPLAYED")) {
		t.Fatal("provider received offline input")
	}
}

func waitReconnectPTY(h *fidelityTerminal, marker string, after int) {
	h.t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		wire := h.snapshot()
		if bytes.Contains(wire[after:], []byte(marker)) {
			return
		}
		select {
		case <-h.changed:
		case <-h.processDone:
			_ = h.slave.Close()
			<-h.readDone
			if bytes.Contains(h.snapshot()[after:], []byte(marker)) {
				return
			}
			h.t.Fatalf("PTY exited (%v) waiting for %q: %q", h.err, marker, h.snapshot()[after:])
		case <-timer.C:
			h.t.Fatalf("PTY timed out waiting for %q: %q", marker, wire[after:])
		}
	}
}

func waitReconnectPTYExit(t *testing.T, h *fidelityTerminal) {
	t.Helper()
	select {
	case <-h.processDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("PTY did not exit after detach: %q", h.snapshot())
	}
}

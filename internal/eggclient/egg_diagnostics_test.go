package eggclient

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/egg"

	"github.com/ehrlich-b/wingthing/internal/testsocket"
)

func TestFailedEggDiagnosticBoundAndRetention(t *testing.T) {
	dir := testsocket.Dir(t)
	if err := os.WriteFile(filepath.Join(dir, "egg.log"), []byte(strings.Repeat("startup\n", 30000)+"actual last startup failure"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"egg.owner", "session.principal", "egg.meta"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	path, err := PreserveEggFailure(dir, errors.New("loopback bind denied"))
	if err != nil {
		t.Fatal(err)
	}
	CleanEggDir(dir)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > failedEggLogBytes+4200 || !strings.Contains(string(data), "actual last startup failure") || !strings.Contains(string(data), "loopback bind denied") {
		t.Fatalf("diagnostic bytes=%d", len(data))
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("diagnostic mode %v %v", info, err)
	}
	for _, name := range []string{"egg.owner", "session.principal", "egg.meta"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("lost identity %s: %v", name, err)
		}
	}
}

func TestPromptReservationsSurviveWingReaping(t *testing.T) {
	for _, name := range []string{"prompt.lock", "prompt.fixture.json"} {
		t.Run(name, func(t *testing.T) {
			dir := testsocket.Dir(t)
			for _, artifact := range []string{name, "egg.owner", "session.principal", "egg.meta"} {
				if err := os.WriteFile(filepath.Join(dir, artifact), []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			CleanEggDir(dir)
			for _, artifact := range []string{name, "egg.owner", "session.principal", "egg.meta"} {
				if _, err := os.Stat(filepath.Join(dir, artifact)); err != nil {
					t.Fatalf("lost %s: %v", artifact, err)
				}
			}
		})
	}
}

func TestReaperSkipsStartingEgg(t *testing.T) {
	if root := os.Getenv("WT_GUARD_HELPER"); root != "" {
		spawnEggExecutable = func() (string, error) { return filepath.Join(root, "handoff-child"), nil }
		_, _ = SpawnEgg(&config.Config{Dir: root}, "handoff", "", &egg.EggConfig{}, 24, 80, root, false, false, false, EggIdentity{}, 0, SpawnEggOpts{Label: "handoff"})
		return
	}

	root := testsocket.Dir(t)
	cfg := &config.Config{Dir: root}
	dir := filepath.Join(root, "eggs", "starting")
	entered, resume := make(chan struct{}), make(chan struct{})
	spawnEggBeforeLog = func() { close(entered); <-resume }
	fixture := filepath.Join(root, "child")
	script := fmt.Sprintf("#!/bin/sh\necho $$ > %q\nsleep 10\n", filepath.Join(dir, "egg.pid"))
	if err := os.WriteFile(fixture, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	spawnEggExecutable = func() (string, error) { return fixture, nil }
	defer func() { spawnEggBeforeLog = nil; spawnEggExecutable = nil }()
	done := make(chan error, 1)
	go func() {
		_, err := SpawnEgg(cfg, "starting", "", &egg.EggConfig{}, 24, 80, root, false, false, false, EggIdentity{}, 0, SpawnEggOpts{Label: "starting"})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("launch before barrier: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("launch barrier timed out")
	}
	ReapDeadEggs(cfg)
	_, labelErr := os.Stat(filepath.Join(dir, "session.name"))
	close(resume)
	if labelErr != nil {
		err := <-done
		t.Fatalf("starting label lost during reap: %v; resumed launch: %v", labelErr, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "egg.pid")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture child did not publish PID")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := <-done; err == nil || strings.Contains(err.Error(), "open egg log") {
		t.Fatalf("resumed log open or expected fixture failure: %v", err)
	}
	// A failure before child start must release the guard and allow a later reap.
	spawnEggBeforeLog = nil
	spawnEggExecutable = func() (string, error) { return filepath.Join(root, "missing"), nil }
	_, err := SpawnEgg(cfg, "failed", "", &egg.EggConfig{}, 24, 80, root, false, false, false, EggIdentity{}, 0, SpawnEggOpts{Label: "failed"})
	if err == nil {
		t.Fatal("expected failed launcher")
	}
	live := filepath.Join(root, "eggs", "live")
	archive := filepath.Join(root, "eggs", "archive")
	for _, d := range []string{live, archive} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(live, "egg.pid"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archive, "chat.jsonl.gz"), []byte("archive"), 0600); err != nil {
		t.Fatal(err)
	}
	ReapDeadEggs(cfg)
	if _, err := os.Stat(filepath.Join(root, "eggs", "failed")); !os.IsNotExist(err) {
		t.Fatalf("failed launch not reaped: %v", err)
	}
	for _, p := range []string{filepath.Join(live, "egg.pid"), filepath.Join(archive, "chat.jsonl.gz")} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("lost neighbor %s: %v", p, err)
		}
	}

	// Kill the launcher after handoff while the child is between token and PID.
	fifo := filepath.Join(root, "continue")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	handoffDir := filepath.Join(root, "eggs", "handoff")
	script = fmt.Sprintf("#!/bin/sh\necho $$ > %q\necho token > %q\nread x < %q\necho $$ > %q\nexec 3>&-\necho released > %q\nread x < %q\n", filepath.Join(root, "child.pid"), filepath.Join(handoffDir, "egg.token"), fifo, filepath.Join(handoffDir, "egg.pid"), filepath.Join(root, "guard-released"), fifo)
	if err := os.WriteFile(filepath.Join(root, "handoff-child"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(os.Args[0], "-test.run=^TestReaperSkipsStartingEgg$")
	helper.Env = append(os.Environ(), "WT_GUARD_HELPER="+root)
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = helper.Process.Kill(); _ = helper.Wait() }()
	waitFile := func(path string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(path); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", path)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFile(filepath.Join(handoffDir, "egg.token"))
	pidData, err := os.ReadFile(filepath.Join(root, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(childPID, syscall.SIGKILL)
	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = helper.Wait()
	ReapDeadEggs(cfg)
	if _, err := os.Stat(filepath.Join(handoffDir, "session.name")); err != nil {
		t.Fatalf("handoff lost after parent death: %v", err)
	}
	f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("continue\n")
	_ = f.Close()
	waitFile(filepath.Join(handoffDir, "egg.pid"))
	waitFile(filepath.Join(root, "guard-released"))
	guard, err := lockEggLaunch(cfg, "handoff", true)
	if err != nil {
		t.Fatalf("guard still held after PID publication: %v", err)
	}
	_ = guard.Close()
	ReapDeadEggs(cfg)
	if _, err := os.Stat(filepath.Join(handoffDir, "egg.pid")); err != nil {
		t.Fatalf("published PID lost: %v", err)
	}
	if err := os.WriteFile(filepath.Join(handoffDir, "egg.pid"), []byte("-1"), 0600); err != nil {
		t.Fatal(err)
	}
	ReapDeadEggs(cfg)
	if _, err := os.Stat(handoffDir); !os.IsNotExist(err) {
		t.Fatalf("dead handoff not reaped: %v", err)
	}
}

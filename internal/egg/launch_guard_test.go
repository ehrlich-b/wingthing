package egg

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPrepareEndpointReleasesInheritedLaunchGuard(t *testing.T) {
	if dir := os.Getenv("WT_TEST_ENDPOINT_DIR"); dir != "" {
		server := &Server{dir: dir, token: "test-token"}
		listener, err := server.prepareEndpoint()
		if err != nil {
			t.Fatal(err)
		}
		defer server.closeEndpoint(listener)
		fmt.Println("endpoint ready")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		return
	}
	dir := shortEndpointTempDir(t)
	path := filepath.Join(dir, "guard")
	guard, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(guard.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestPrepareEndpointReleasesInheritedLaunchGuard$")
	child.Env = append(os.Environ(), "WT_TEST_ENDPOINT_DIR="+dir, "WT_EGG_LAUNCH_GUARD_FD=3")
	child.ExtraFiles = []*os.File{guard}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	_ = guard.Close()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "endpoint ready\n" {
		t.Fatalf("child endpoint: %q: %v", line, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "egg.pid")); err != nil {
		t.Fatalf("PID not published: %v", err)
	}
	contender, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer contender.Close()
	if err := syscall.Flock(int(contender.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("production child retained launch guard after PID publication: %v", err)
	}
	_, _ = stdin.Write([]byte("done\n"))
	_ = stdin.Close()
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
}

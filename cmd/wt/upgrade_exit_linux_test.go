package main

import (
	"golang.org/x/sys/unix"
	"testing"
)

// Register while the owned process is alive, then wait for its exit event.
// File cleanup can precede process exit and is not itself a survivor check.
func upgradeWatchExit(t *testing.T, pid int) func() {
	t.Helper()
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return func() {
		t.Helper()
		for {
			events := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			_, err := unix.Poll(events, -1)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if events[0].Revents&unix.POLLIN == 0 {
				t.Fatalf("unexpected process exit event: %v", events)
			}
			return
		}
	}
}

package main

import (
	"golang.org/x/sys/unix"
	"testing"
)

func upgradeWatchExit(t *testing.T, pid int) func() {
	t.Helper()
	fd, err := unix.Kqueue()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	change := []unix.Kevent_t{{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}}
	if _, err := unix.Kevent(fd, change, nil, nil); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		events := make([]unix.Kevent_t, 1)
		for {
			n, err := unix.Kevent(fd, nil, events, nil)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if n != 1 || events[0].Fflags&unix.NOTE_EXIT == 0 {
				t.Fatalf("unexpected process exit event: %v", events)
			}
			return
		}
	}
}

package egg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadPTYClosesInputAuditOnEarlyExit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		forceStop bool
	}{
		{name: "empty_read"},
		{name: "forced_stop", forceStop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "audit.log")
			auditor, err := newInputAuditor(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = auditor.file.Close() })
			auditor.Process([]byte("complete line\npartial input"))
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			stop := make(chan struct{})
			if tc.forceStop {
				if _, err := writer.Write([]byte("output")); err != nil {
					t.Fatal(err)
				}
				close(stop)
			} else if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			sess := &Session{audit: true, auditor: auditor, ptmx: reader, replay: newReplayBuffer(""), vtermCh: make(chan vtermMsg), ptyStop: stop, done: make(chan struct{}), StartedAt: time.Now()}
			(&Server{dir: dir}).readPTY(sess)
			if _, err := auditor.file.Write([]byte("unexpected")); !errors.Is(err, os.ErrClosed) {
				t.Errorf("audit file write after exit: %v, want closed", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "\tcomplete line\n") || !strings.Contains(string(data), "\tpartial input\n") {
				t.Errorf("audit lost input: %q", data)
			}
		})
	}
}

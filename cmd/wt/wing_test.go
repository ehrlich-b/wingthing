package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ehrlich-b/wingthing/internal/auth"
	"github.com/ehrlich-b/wingthing/internal/daemonctl"
)

func TestWingStatusJSON(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WINGTHING_DIR", dir)
	t.Setenv("WINGTHING_PREVIEW_DIR", dir)
	var requests atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer relay.Close()

	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "config.yaml"), "roost_url: "+relay.URL+"\n")
	if err := auth.NewTokenStore(dir).Save(&auth.DeviceToken{Token: "fixture-token"}); err != nil {
		t.Fatal(err)
	}

	run := func() (string, error) {
		cmd := newRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"wing", "status", "--json"})
		err := cmd.Execute()
		return out.String(), err
	}
	check := func(wantRunning bool, wantPID int, wantState string) {
		t.Helper()
		out, err := run()
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Running *bool  `json:"running"`
			PID     int    `json:"pid"`
			State   string `json:"state"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("expected one JSON object, got %q: %v", out, err)
		}
		if got.Running == nil || *got.Running != wantRunning || got.PID != wantPID || got.State != wantState {
			t.Fatalf("unexpected wing status: %s", out)
		}
		t.Logf("wing status --json: %s", strings.TrimSpace(out))
	}
	check(false, 0, "")

	// Keep a disposable process alive with the foreground wing argv shape.
	write(filepath.Join(dir, "wing"), "read -r line\n")
	child := exec.Command("sh", "wing", "start", "--foreground")
	child.Dir = dir
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Wait()
	defer stdin.Close()
	write(daemonctl.WingPidPath(), fmt.Sprint(child.Process.Pid))
	daemonctl.WriteWingStatusForRoost("local", "", relay.URL)
	check(true, child.Process.Pid, "local")

	// Even a recorded relay-backed state must use only local metadata.
	daemonctl.WriteWingStatusForRoost("connected", "", relay.URL)
	check(true, child.Process.Pid, "connected")
	if got := requests.Load(); got != 0 {
		t.Fatalf("status made %d relay requests", got)
	}

	pidPath := daemonctl.WingPidPath()
	for _, invalid := range []string{"invalid", "0", "-1"} {
		write(pidPath, invalid)
		if out, err := run(); err == nil || out != "" {
			t.Fatalf("malformed PID %q: output %q, error %v", invalid, out, err)
		}
	}
	if err := os.Mkdir(daemonctl.RoostPidPath(), 0700); err != nil {
		t.Fatal(err)
	}
	write(pidPath, fmt.Sprint(child.Process.Pid))
	if out, err := run(); err == nil || out != "" {
		t.Fatalf("unreadable PID: output %q, error %v", out, err)
	}
}

func TestLocalOnlyWingRejectsRelayAndOrganizationFlags(t *testing.T) {
	for _, conflict := range [][]string{{"--local"}, {"--roost", "http://relay.example"}, {"--org", "example"}} {
		cmd := wingStartCmd()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(append([]string{"--foreground", "--local-only"}, conflict...))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--local-only cannot be combined") {
			t.Fatalf("conflicting local-only flags %v: %v", conflict, err)
		}
	}
}

func TestFormatUserIdentity(t *testing.T) {
	tests := []struct {
		name string
		info auth.UserInfo
		want string
	}{
		{
			"full info",
			auth.UserInfo{DisplayName: "Test User", Email: "user@example.com", Provider: "github"},
			"Test User (user@example.com) via github",
		},
		{
			"email only",
			auth.UserInfo{Email: "user@example.com", Provider: "google"},
			"user@example.com via google",
		},
		{
			"name only",
			auth.UserInfo{DisplayName: "Test User"},
			"Test User",
		},
		{
			"name and provider",
			auth.UserInfo{DisplayName: "Test User", Provider: "github"},
			"Test User via github",
		},
		{
			"user_id fallback",
			auth.UserInfo{UserID: "abc123"},
			"abc123",
		},
		{
			"empty",
			auth.UserInfo{},
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatUserIdentity(&tt.info)
			if got != tt.want {
				t.Errorf("formatUserIdentity(%+v) = %q, want %q", tt.info, got, tt.want)
			}
		})
	}
}

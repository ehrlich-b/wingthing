package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/ehrlich-b/wingthing/internal/cmdutil"
	"github.com/ehrlich-b/wingthing/internal/config"
	"github.com/ehrlich-b/wingthing/internal/control"
	"github.com/ehrlich-b/wingthing/internal/controlsocket"
	"github.com/ehrlich-b/wingthing/internal/daemonctl"
	"github.com/ehrlich-b/wingthing/internal/egg"
	"github.com/ehrlich-b/wingthing/internal/procinfo"
)

const claudeWingStartupTimeout = 10 * time.Second

type claudeStartupFailure struct {
	cause      error
	diagnostic control.LaunchDiagnostic
}

func (e *claudeStartupFailure) Error() string                              { return e.cause.Error() }
func (e *claudeStartupFailure) Unwrap() error                              { return e.cause }
func (e *claudeStartupFailure) LaunchDiagnostic() control.LaunchDiagnostic { return e.diagnostic }

func localWingStartupError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// A socket deadline can wake before context's timer goroutine is scheduled.
	// Report the elapsed startup deadline rather than a misleading handshake loss.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// ensureClaudeWing only starts a missing runtime for the implicit local owner.
func ensureClaudeWing(ctx context.Context, dir, clientName string) (*controlsocket.Client, error) {
	return connectLocalWing(ctx, dir, controlsocket.Hello{Client: clientName}, clientName == "", nil)
}

// connectLocalWing returns the authenticated connection used for admission.
// A handshake or policy refusal is authoritative, and a live unready daemon
// is never restarted.
func connectLocalWing(ctx context.Context, dir string, hello controlsocket.Hello, autostart bool, onStart func()) (*controlsocket.Client, error) {
	startup, cancel := context.WithTimeout(ctx, claudeWingStartupTimeout)
	defer cancel()
	client, err := controlsocket.Dial(startup, dir, hello)
	if startupErr := localWingStartupError(startup); startupErr != nil {
		if client != nil {
			_ = client.Close()
		}
		return nil, startupErr
	}
	if err == nil || controlsocket.ExpectedWingID(ctx) != "" || !autostart || !errors.Is(err, controlsocket.ErrNoLocalWing) {
		return client, err
	}
	// Load validates the selected channel and state before lifecycle mutations;
	// never fall back to a different directory on configuration failure.
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if cfg.Dir != dir {
		return nil, errors.New("selected wing state changed during Claude startup")
	}
	wc, err := config.LoadWingConfig(dir)
	if err != nil {
		return nil, err
	}
	// The runtime historically falls back from an unreadable default egg.yaml.
	// Implicit startup must not silently replace an existing isolation policy.
	policyPath := wc.EggConfig
	if policyPath == "" {
		policyPath = filepath.Join(dir, "egg.yaml")
		if _, err := os.Lstat(policyPath); errors.Is(err, os.ErrNotExist) {
			policyPath = ""
		} else if err != nil {
			return nil, err
		}
	} else if !filepath.IsAbs(policyPath) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		policyPath = filepath.Join(home, policyPath)
	}
	if policyPath != "" {
		if _, err := egg.ResolveEggConfig(policyPath); err != nil {
			return nil, control.WithLaunchDiagnostic(err, control.LaunchDiagnostic{Stage: "connect/startup", Reason: "preparation_failed", PolicyOrigin: "selected policy", PolicyPath: policyPath})
		}
	}
	lock, err := daemonctl.AcquireDaemonLifecycleLockContext(startup)
	if err != nil {
		return nil, err
	}
	// Another caller may have completed startup while we waited for the lock.
	client, err = controlsocket.Dial(startup, dir, hello)
	if startupErr := localWingStartupError(startup); startupErr != nil {
		cmdutil.CloseWithLog("daemon lifecycle lock", lock)
		if client != nil {
			_ = client.Close()
		}
		return nil, startupErr
	}
	if err == nil || !errors.Is(err, controlsocket.ErrNoLocalWing) {
		cmdutil.CloseWithLog("daemon lifecycle lock", lock)
		return client, err
	}
	pid, _, err := daemonctl.ReadDaemon()
	var exited <-chan struct{}
	if errors.Is(err, daemonctl.ErrNoDaemonRunning) {
		if err := startup.Err(); err != nil {
			cmdutil.CloseWithLog("daemon lifecycle lock", lock)
			return nil, err
		}
		child, startErr := startBackgroundWing([]string{"wing", "start", "--foreground", "--local-only"})
		if startErr != nil {
			cmdutil.CloseWithLog("daemon lifecycle lock", lock)
			return nil, startErr
		}
		pid = child.Process.Pid
		done := make(chan struct{})
		exited = done
		// Reap an early exit before checking ownership. Release alone leaves a
		// zombie while this launching CLI lives, which looks alive to kill(0).
		// Waiting does not bind the child's lifetime to caller cancellation.
		go func() { _ = child.Wait(); close(done) }()
	} else if err != nil {
		cmdutil.CloseWithLog("daemon lifecycle lock", lock)
		return nil, fmt.Errorf("inspect daemon state: %w", err)
	}
	cmdutil.CloseWithLog("daemon lifecycle lock", lock)
	if exited != nil && onStart != nil {
		onStart()
	}
	// Release the lock once metadata is durable. All callers now wait for the
	// same daemon, and cancelling one wait must not terminate another's runtime.
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	exitError := func() error {
		// Revalidate under the lifecycle lock before removing exited metadata.
		if lock, lockErr := daemonctl.AcquireDaemonLifecycleLockContext(startup); lockErr == nil {
			if _, _, readErr := daemonctl.ReadDaemon(); errors.Is(readErr, daemonctl.ErrNoDaemonRunning) {
				if err := cmdutil.RemoveFiles(daemonctl.WingArgsPath(), daemonctl.WingStatusPath()); err != nil {
					log.Printf("clean exited wing metadata: %v", err)
				}
			}
			cmdutil.CloseWithLog("daemon lifecycle lock", lock)
		}
		origin := "built-in defaults"
		if policyPath != "" {
			origin = "selected policy"
		}
		return &claudeStartupFailure{cause: fmt.Errorf("wing daemon exited before readiness; inspect %s", daemonctl.WingLogPath()), diagnostic: control.LaunchDiagnostic{Stage: "connect/startup", Reason: "startup_exited", PolicyOrigin: origin, PolicyPath: policyPath}}
	}
	for {
		client, err = controlsocket.Dial(startup, dir, hello)
		if err == nil {
			return client, nil
		}
		if startup.Err() != nil {
			return nil, fmt.Errorf("local wing readiness: %w; inspect %s", startup.Err(), daemonctl.WingLogPath())
		}
		if !errors.Is(err, controlsocket.ErrNoLocalWing) {
			return nil, err
		}
		if !procinfo.OwnedProcessIsAlive(pid) {
			return nil, exitError()
		}
		select {
		case <-exited:
			return nil, exitError()
		case <-startup.Done():
			return nil, fmt.Errorf("local wing readiness: %w; inspect %s", startup.Err(), daemonctl.WingLogPath())
		case <-ticker.C:
		}
	}
}

// stop joins the timer goroutine before attach can write provider output.
func claudeStartupProgress(out io.Writer) (stop func()) {
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-timer.C:
			_, _ = fmt.Fprint(out, "\rStarting local Claude...")
		}
		<-done
		_, _ = fmt.Fprint(out, "\r\x1b[2K")
	}()
	return func() { close(done); <-stopped }
}

package eggclient

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/ehrlich-b/wingthing/internal/config"
)

// The lock file lives outside the transient session directory and is never
// unlinked: all participants must lock the same inode across reaping.
func lockEggLaunch(cfg *config.Config, sessionID string, nonblocking bool) (*os.File, error) {
	dir := filepath.Join(cfg.Dir, "egg-launch-locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, sessionID+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	flags := syscall.LOCK_EX
	if nonblocking {
		flags |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), flags); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock egg launch: %w", err)
	}
	return f, nil
}

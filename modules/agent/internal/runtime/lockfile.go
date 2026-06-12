// SPDX-License-Identifier: AGPL-3.0-or-later
package runtime

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
)

// LockFile is a PID file lock. The agent refuses to start a second process
// while another one already runs (cf. EPIC-AG-02 risk: multi-process
// confusion).
type LockFile struct {
	path string
	f    *os.File
}

// AcquireLock opens an exclusive flock on `path`. If another process holds
// the lock, returns an error containing the existing PID.
func AcquireLock(path string) (*LockFile, error) {
	// #nosec G304 -- path is the agent's own lock file; resolved from config.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		// #nosec G304 -- path is the agent's own lock file; resolved from config.
		buf, _ := os.ReadFile(path)
		_ = f.Close()
		return nil, fmt.Errorf("agent already running (pid %s): %w", string(buf), err)
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, err := f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &LockFile{path: path, f: f}, nil
}

// Release frees the lock and removes the file.
func (l *LockFile) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	_ = os.Remove(l.path)
}

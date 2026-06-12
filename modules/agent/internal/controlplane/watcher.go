// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

// watchInterval is the debounce window for filesystem events. Atomic
// rotations (write tmp → rename) fire several events within microseconds;
// debouncing means we Reload() once at the end of the burst rather than
// hitting half-written state.
const watchInterval = 250 * time.Millisecond

// WatchCertFiles watches the directories containing cert and key for
// changes, and atomically reloads the CertStore when either path is
// rewritten. Out-of-band rotation (Vault Agent, cert-manager, an OS
// post-install hook, an operator running our rotate script) thus takes
// effect without restarting the agent or even cycling the gRPC connection.
//
// Returns when ctx is cancelled or the underlying watcher errors. Caller
// is expected to run this in an errgroup alongside the controlplane Run
// loop.
func WatchCertFiles(ctx context.Context, store *CertStore, certPath, keyPath string, logger *slog.Logger) error {
	if store == nil {
		return errors.New("nil cert store")
	}
	if logger == nil {
		logger = slog.Default()
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()

	// Watch the parent directories rather than the files themselves: many
	// rotation flows replace the inode (write-tmp + rename), which detaches
	// a per-file watch. Dir watches survive that and surface CREATE on the
	// final path as the rotation completes.
	dirs := map[string]struct{}{
		filepath.Dir(certPath): {},
		filepath.Dir(keyPath):  {},
	}
	for d := range dirs {
		if err := w.Add(d); err != nil {
			return err
		}
	}

	cert := filepath.Clean(certPath)
	key := filepath.Clean(keyPath)
	var pending *time.Timer
	fire := func() {
		if err := store.Reload(); err != nil {
			logger.Warn("cert reload failed", "err", err)
			return
		}
		leaf := store.Current()
		if leaf == nil {
			return
		}
		logger.Info("cert reloaded from disk",
			"not_after", leaf.NotAfter,
			"serial", leaf.SerialNumber.String())
	}

	for {
		select {
		case <-ctx.Done():
			if pending != nil {
				pending.Stop()
			}
			return nil
		case ev, ok := <-w.Events:
			if !ok {
				return errors.New("fsnotify event channel closed")
			}
			path := filepath.Clean(ev.Name)
			// A15: if a watched directory is itself removed or renamed, the
			// inotify watch on it is dropped and out-of-band rotation would
			// silently stop being detected. Re-add the watch (the dir is
			// typically recreated immediately by the rotation tooling) and
			// trigger a reload in case the swap completed before we re-armed.
			if _, watched := dirs[path]; watched && ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				if err := w.Add(path); err != nil {
					logger.Warn("re-add cert dir watch failed", "dir", path, "err", err)
				} else {
					logger.Info("re-added cert dir watch after remove/rename", "dir", path)
				}
				if pending != nil {
					pending.Stop()
				}
				pending = time.AfterFunc(watchInterval, fire)
				continue
			}
			// Filter to events on the cert or key path. Other files in the
			// directory (e.g. .prev archives, pid files) are ignored.
			if path != cert && path != key {
				continue
			}
			// Only act on events that imply the file is now in its final
			// state. CREATE catches the rename(2)-into-place tail of an
			// atomic write; WRITE catches in-place edits; CHMOD is irrelevant.
			if ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) == 0 {
				continue
			}
			if pending != nil {
				pending.Stop()
			}
			pending = time.AfterFunc(watchInterval, fire)
		case err, ok := <-w.Errors:
			if !ok {
				return errors.New("fsnotify error channel closed")
			}
			logger.Warn("fsnotify error", "err", err)
		}
	}
}

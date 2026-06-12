// SPDX-License-Identifier: AGPL-3.0-or-later
package controlplane

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestWatchCertFiles_reloadsOnAtomicSwap(t *testing.T) {
	dir := t.TempDir()
	cert, key := generateLeafForTest(t, dir, time.Now().Add(24*time.Hour))
	store, err := NewCertStore(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	originalSerial := store.Current().SerialNumber.String()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() { _ = WatchCertFiles(ctx, store, cert, key, silent) }()

	// Give the watcher a beat to install its inotify/kqueue subscription
	// before we mutate the files. Without this the events we care about
	// are emitted before the watcher is listening, and the test races.
	time.Sleep(100 * time.Millisecond)

	// Replace cert+key in place using the same atomic-write semantics
	// the rotate handler uses in production.
	_, _ = generateLeafForTest(t, dir, time.Now().Add(48*time.Hour))

	// Wait up to 2 s for the debounced reload to land. The watcher's
	// own debounce window is 250 ms; anything past that and something
	// is structurally wrong.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if store.Current().SerialNumber.String() != originalSerial {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("watcher did not reload cert within deadline (still serial %s)", originalSerial)
}
